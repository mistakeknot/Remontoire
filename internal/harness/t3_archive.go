package harness

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mistakeknot/Remontoire/internal/adapters"
)

const (
	t3ArchiveTimeout   = 20 * time.Second
	t3RevokeTimeout    = 5 * time.Second
	t3MaxArchiveReply  = 1 << 20
	t3MaxArchiveFrames = 1024
)

// T3Archiver archives a finished T3 thread. `t3` has no archive command, so it
// sends thread.archive over the local server's websocket with a short-lived
// session that it revokes afterwards.
type T3Archiver struct {
	Binary  string
	BaseDir string
	Runner  adapters.Runner
}

// Archive hides the thread. It gives up after t3ArchiveTimeout or when ctx ends,
// and then still revokes its session. Its errors carry no token or ticket.
func (a T3Archiver) Archive(ctx context.Context, threadID string) (err error) {
	if a.Runner == nil {
		return fmt.Errorf("t3 runner is required")
	}
	ctx, cancel := context.WithTimeout(ctx, t3ArchiveTimeout)
	defer cancel()
	environment, cleanup, err := safeEnvironment()
	if err != nil {
		return fmt.Errorf("t3 environment: %w", err)
	}
	defer cleanup()

	var server struct {
		URL string `json:"url"`
	}
	if err := a.cli(ctx, environment, &server, []string{"mcp", "url"}, "--json"); err != nil {
		return err
	}
	base, err := url.Parse(server.URL)
	if err != nil {
		return fmt.Errorf("t3 server URL is invalid")
	}
	// The session token goes to this address, so it has to be this machine.
	if ip := net.ParseIP(base.Hostname()); base.Scheme != "http" || base.Port() == "" || (base.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback())) {
		return fmt.Errorf("t3 server URL %q is not a loopback http address with a port", base.Redacted())
	}

	var session struct {
		SessionID string `json:"sessionId"`
		Token     string `json:"token"`
	}
	var ticket string
	defer func() { err = redactSecrets(err, session.Token, ticket, url.QueryEscape(ticket)) }()
	issueErr := a.cli(ctx, environment, &session, []string{"auth", "session", "issue"},
		"--ttl", "2m", "--scope", "orchestration:operate", "--label", "remontoire-archive", "--json")
	if session.SessionID != "" {
		defer func() {
			revoke, cancel := context.WithTimeout(context.WithoutCancel(ctx), t3RevokeTimeout)
			defer cancel()
			revokeErr := a.cli(revoke, environment, nil, []string{"auth", "session", "revoke"}, session.SessionID)
			switch {
			case revokeErr == nil:
			case err == nil:
				err = fmt.Errorf("the thread was archived, but the session was not revoked: %w", revokeErr)
			default:
				err = errors.Join(err, revokeErr)
			}
		}()
	}
	if issueErr != nil {
		return issueErr
	}
	if session.SessionID == "" || session.Token == "" {
		return fmt.Errorf("t3 issued no session")
	}

	if ticket, err = t3WebsocketTicket(ctx, base.Host, session.Token); err != nil {
		return err
	}
	return t3DispatchArchive(ctx, base.Host, ticket, threadID)
}

// redactSecrets removes each non-empty secret from the text of err.
func redactSecrets(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	message := err.Error()
	for _, secret := range secrets {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[REDACTED]")
		}
	}
	if message == err.Error() {
		return err
	}
	return &redactedError{message: message, cause: err}
}

// cli runs `t3 <command> [--base-dir dir] <rest>` and decodes its JSON output
// into target, also when the run fails, so that a session issued just before a
// failure can still be revoked. Errors quote neither stdout, which can hold the
// session token, nor stderr.
func (a T3Archiver) cli(ctx context.Context, environment []string, target any, command []string, rest ...string) error {
	name := "t3 " + strings.Join(command, " ")
	args := append([]string(nil), command...)
	if a.BaseDir != "" {
		args = append(args, "--base-dir", a.BaseDir)
	}
	binary := a.Binary
	if binary == "" {
		binary = "t3"
	}
	result, runErr := a.Runner.Run(ctx, adapters.Invocation{Name: binary, Args: append(args, rest...), Env: environment})
	var decodeErr error
	if target != nil {
		decodeErr = json.Unmarshal(result.Stdout, target)
	}
	if runErr != nil {
		var commandErr *adapters.CommandError
		if errors.As(runErr, &commandErr) && commandErr.ExitCode >= 0 {
			return fmt.Errorf("%s exited %d", name, commandErr.ExitCode)
		}
		return fmt.Errorf("%s: %w", name, runErr)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("%s exited %d", name, result.ExitCode)
	}
	if decodeErr != nil {
		return fmt.Errorf("decode %s output: %w", name, decodeErr)
	}
	return nil
}

func t3WebsocketTicket(ctx context.Context, host, token string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+host+"/api/auth/websocket-ticket", nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{
		// No proxy and no redirect: the token stays on this machine.
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("t3 websocket ticket: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("t3 websocket ticket: %s", response.Status)
	}
	var body struct {
		Ticket string `json:"ticket"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<16)).Decode(&body); err != nil || body.Ticket == "" {
		return "", fmt.Errorf("t3 websocket ticket: no ticket in the reply")
	}
	return body.Ticket, nil
}

// t3DispatchArchive sends one thread.archive command and waits for its result.
func t3DispatchArchive(ctx context.Context, host, ticket, threadID string) error {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	message, err := json.Marshal(map[string]any{
		"_tag": "Request", "id": "1", "tag": "orchestration.dispatchCommand", "headers": []any{},
		"payload": map[string]any{
			"type": "thread.archive", "threadId": threadID,
			"commandId": fmt.Sprintf("remontoire-archive:%x", nonce),
		},
	})
	if err != nil {
		return err
	}

	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", host)
	if err != nil {
		return fmt.Errorf("t3 websocket: %w", err)
	}
	defer conn.Close()
	// Unblock reads and writes as soon as ctx ends.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	query := url.Values{"orchestrationProtocol": {"2"}, "wsTicket": {ticket}}
	upgrade, err := http.NewRequest(http.MethodGet, "http://"+host+"/ws?"+query.Encode(), nil)
	if err != nil {
		// The parse error would quote the URL, which holds the ticket.
		return fmt.Errorf("t3 websocket: cannot build the upgrade request")
	}
	key := base64.StdEncoding.EncodeToString(nonce)
	upgrade.Header.Set("Upgrade", "websocket")
	upgrade.Header.Set("Connection", "Upgrade")
	upgrade.Header.Set("Sec-WebSocket-Version", "13")
	upgrade.Header.Set("Sec-WebSocket-Key", key)
	if err := upgrade.Write(conn); err != nil {
		return fmt.Errorf("t3 websocket: %w", err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, upgrade)
	if err != nil {
		return fmt.Errorf("t3 websocket: %w", err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		return fmt.Errorf("t3 websocket: %s", response.Status)
	}
	if !headerHasToken(response.Header, "Upgrade", "websocket") || !headerHasToken(response.Header, "Connection", "upgrade") ||
		response.Header.Get("Sec-WebSocket-Accept") != websocketAccept(key) {
		return fmt.Errorf("t3 websocket: the reply is not a websocket upgrade")
	}
	if err := writeWebsocketFrame(conn, websocketText, message); err != nil {
		return fmt.Errorf("t3 websocket: %w", err)
	}

	frames := t3MaxArchiveFrames
	for {
		data, err := readWebsocketMessage(reader, conn, &frames)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			}
			return fmt.Errorf("t3 archive reply: %w", err)
		}
		var reply struct {
			Tag       string `json:"_tag"`
			RequestID string `json:"requestId"`
			Exit      struct {
				Tag   string          `json:"_tag"`
				Cause json.RawMessage `json:"cause"`
			} `json:"exit"`
		}
		if err := json.Unmarshal(data, &reply); err != nil {
			return fmt.Errorf("t3 archive reply: %w", err)
		}
		switch reply.Tag {
		case "Exit":
			if reply.RequestID != "1" {
				continue
			}
			if reply.Exit.Tag == "Success" {
				return nil
			}
			return fmt.Errorf("t3 refused the archive: %s", errorText(string(reply.Exit.Cause), maxErrorDetail))
		case "Defect", "ClientProtocolError":
			return fmt.Errorf("t3 archive failed: %s", errorText(string(data), maxErrorDetail))
		}
	}
}

func headerHasToken(header http.Header, name, token string) bool {
	for _, value := range header.Values(name) {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// websocketAccept is the Sec-WebSocket-Accept value that answers key (RFC 6455).
func websocketAccept(key string) string {
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// The websocket opcodes that this client handles.
const (
	websocketContinuation = 0x0
	websocketText         = 0x1
	websocketClose        = 0x8
	websocketPing         = 0x9
	websocketPong         = 0xa
)

// writeWebsocketFrame writes one final, masked client frame. The messages here
// are far below the 64 KiB that a 16-bit length holds.
func writeWebsocketFrame(w io.Writer, opcode byte, payload []byte) error {
	if len(payload) > 0xffff {
		return fmt.Errorf("websocket payload is %d bytes", len(payload))
	}
	frame := []byte{0x80 | opcode}
	if len(payload) < 126 {
		frame = append(frame, 0x80|byte(len(payload)))
	} else {
		frame = binary.BigEndian.AppendUint16(append(frame, 0x80|126), uint16(len(payload)))
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	frame = append(frame, mask[:]...)
	for i, b := range payload {
		frame = append(frame, b^mask[i%4])
	}
	_, err := w.Write(frame)
	return err
}

// readWebsocketMessage returns the next text message, joining its fragments and
// answering pings. frames is how many more frames the server may send, which
// bounds a stream of control or empty frames.
func readWebsocketMessage(r io.Reader, w io.Writer, frames *int) ([]byte, error) {
	var message []byte
	fragmented := false
	for {
		if *frames <= 0 {
			return nil, fmt.Errorf("too many websocket frames")
		}
		*frames--
		var head [2]byte
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return nil, err
		}
		final, opcode := head[0]&0x80 != 0, head[0]&0x0f
		length := uint64(head[1] & 0x7f)
		switch length {
		case 126:
			var extended [2]byte
			if _, err := io.ReadFull(r, extended[:]); err != nil {
				return nil, err
			}
			length = uint64(binary.BigEndian.Uint16(extended[:]))
		case 127:
			var extended [8]byte
			if _, err := io.ReadFull(r, extended[:]); err != nil {
				return nil, err
			}
			length = binary.BigEndian.Uint64(extended[:])
		}
		var valid bool
		switch opcode {
		case websocketText:
			valid = !fragmented
		case websocketContinuation:
			valid = fragmented
		case websocketClose, websocketPing, websocketPong:
			valid = final && length <= 125
		}
		// No extension is negotiated, and a server frame is never masked.
		if !valid || head[0]&0x70 != 0 || head[1]&0x80 != 0 || length > t3MaxArchiveReply-uint64(len(message)) {
			return nil, fmt.Errorf("unexpected websocket frame")
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, err
		}
		switch opcode {
		case websocketPing:
			if err := writeWebsocketFrame(w, websocketPong, payload); err != nil {
				return nil, err
			}
		case websocketPong:
		case websocketClose:
			return nil, fmt.Errorf("t3 closed the websocket")
		default:
			message = append(message, payload...)
			if final {
				return message, nil
			}
			fragmented = true
		}
	}
}
