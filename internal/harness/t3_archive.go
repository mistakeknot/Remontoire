package harness

import (
	"bufio"
	"context"
	"crypto/rand"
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
	t3ArchiveTimeout  = 30 * time.Second
	t3MaxArchiveReply = 1 << 20
)

// T3Archiver archives a finished T3 thread. `t3` has no archive command, so it
// sends thread.archive over the local server's websocket with a short-lived
// session that it revokes afterwards.
type T3Archiver struct {
	Binary  string
	BaseDir string
	Runner  adapters.Runner
}

func (a T3Archiver) Archive(ctx context.Context, threadID string) (err error) {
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
		return fmt.Errorf("t3 server URL: %w", err)
	}
	// The session token goes to this address, so it has to be this machine.
	if ip := net.ParseIP(base.Hostname()); base.Scheme != "http" || (base.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback())) {
		return fmt.Errorf("t3 server URL %q is not a loopback http address", server.URL)
	}

	var session struct {
		SessionID string `json:"sessionId"`
		Token     string `json:"token"`
	}
	if err := a.cli(ctx, environment, &session, []string{"auth", "session", "issue"},
		"--ttl", "2m", "--scope", "orchestration:operate", "--label", "remontoire-archive", "--json"); err != nil {
		return err
	}
	if session.SessionID == "" || session.Token == "" {
		return fmt.Errorf("t3 issued no session")
	}
	defer func() {
		revoke, cancel := context.WithTimeout(context.WithoutCancel(ctx), t3ArchiveTimeout)
		defer cancel()
		if revokeErr := a.cli(revoke, environment, nil, []string{"auth", "session", "revoke"}, session.SessionID); revokeErr != nil {
			err = errors.Join(err, revokeErr)
		}
	}()

	ticket, err := t3WebsocketTicket(ctx, base.Host, session.Token)
	if err != nil {
		return err
	}
	return t3DispatchArchive(ctx, base.Host, ticket, threadID)
}

// cli runs `t3 <command> [--base-dir dir] <rest>` and decodes its JSON output
// into target. Errors never quote stdout, which can hold the session token.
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
	result, err := a.Runner.Run(ctx, adapters.Invocation{Name: binary, Args: append(args, rest...), Env: environment})
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("%s exited %d", name, result.ExitCode)
	}
	if target == nil {
		return nil
	}
	if err := json.Unmarshal(result.Stdout, target); err != nil {
		return fmt.Errorf("decode %s output: %w", name, err)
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
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return fmt.Errorf("t3 websocket: %w", err)
		}
	}

	query := url.Values{"orchestrationProtocol": {"2"}, "wsTicket": {ticket}}
	upgrade, err := http.NewRequest(http.MethodGet, "http://"+host+"/ws?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	upgrade.Header.Set("Upgrade", "websocket")
	upgrade.Header.Set("Connection", "Upgrade")
	upgrade.Header.Set("Sec-WebSocket-Version", "13")
	upgrade.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(nonce))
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
	if err := writeWebsocketFrame(conn, websocketText, message); err != nil {
		return fmt.Errorf("t3 websocket: %w", err)
	}

	for {
		data, err := readWebsocketMessage(reader, conn)
		if err != nil {
			return fmt.Errorf("t3 archive reply: %w", err)
		}
		var reply struct {
			Tag  string `json:"_tag"`
			Exit struct {
				Tag   string          `json:"_tag"`
				Cause json.RawMessage `json:"cause"`
			} `json:"exit"`
		}
		if err := json.Unmarshal(data, &reply); err != nil {
			return fmt.Errorf("t3 archive reply: %w", err)
		}
		switch {
		case reply.Tag == "Exit" && reply.Exit.Tag == "Success":
			return nil
		case reply.Tag == "Exit":
			return fmt.Errorf("t3 refused the archive: %s", errorText(string(reply.Exit.Cause), maxErrorDetail))
		case reply.Tag == "Defect":
			return fmt.Errorf("t3 archive failed: %s", errorText(string(data), maxErrorDetail))
		}
	}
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

// readWebsocketMessage returns the next data message, joining its fragments and
// answering pings.
func readWebsocketMessage(r io.Reader, w io.Writer) ([]byte, error) {
	var message []byte
	for {
		var head [2]byte
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return nil, err
		}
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
		if head[1]&0x80 != 0 || length > t3MaxArchiveReply-uint64(len(message)) {
			return nil, fmt.Errorf("unexpected websocket frame")
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, err
		}
		switch head[0] & 0x0f {
		case websocketPing:
			if err := writeWebsocketFrame(w, websocketPong, payload); err != nil {
				return nil, err
			}
		case websocketPong:
		case websocketClose:
			return nil, fmt.Errorf("t3 closed the websocket")
		default:
			message = append(message, payload...)
			if head[0]&0x80 != 0 {
				return message, nil
			}
		}
	}
}
