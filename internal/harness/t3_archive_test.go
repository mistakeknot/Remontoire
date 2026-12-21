package harness

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mistakeknot/Remontoire/internal/adapters"
)

func TestT3NamesTheThreadOnceOutputIsSaved(t *testing.T) {
	runner := &fakeRunner{responses: []adapters.Result{t3Completed(t, json.RawMessage(noOpJudgmentJSON()))}}
	backend := t3Fixture(runner)
	request := judgmentRequest(t.TempDir())
	_, meta, err := backend.Judge(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if meta.ThreadID != "thread-1" {
		t.Fatalf("thread = %q", meta.ThreadID)
	}
	if saved, err := os.ReadFile(request.OutputPath); err != nil || string(saved) != noOpJudgmentJSON() {
		t.Fatalf("saved = %q, %v", saved, err)
	}
}

func TestT3NamesNoThreadForUnsavedOutput(t *testing.T) {
	completed := t3Completed(t, json.RawMessage(noOpJudgmentJSON()))
	cases := map[string]struct {
		result     adapters.Result
		outputPath string
	}{
		"unfinished":     {result: t3Result(t, map[string]any{"threadId": "thread-1", "status": "running"}), outputPath: "judgment.json"},
		"failed":         {result: t3Result(t, map[string]any{"threadId": "thread-1", "status": "failed", "error": "boom"}), outputPath: "judgment.json"},
		"rejected":       {result: t3Completed(t, map[string]any{}), outputPath: "judgment.json"},
		"not saved":      {result: completed, outputPath: filepath.Join("missing", "judgment.json")},
		"no output path": {result: completed},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			backend := t3Fixture(&fakeRunner{responses: []adapters.Result{tc.result}})
			request := judgmentRequest(t.TempDir())
			if tc.outputPath == "" {
				request.OutputPath = ""
			} else {
				request.OutputPath = filepath.Join(filepath.Dir(request.OutputPath), tc.outputPath)
			}
			if _, meta, _ := backend.Judge(context.Background(), request); meta.ThreadID != "" {
				t.Fatalf("named thread %q", meta.ThreadID)
			}
		})
	}
}

// fakeT3Server answers the ticket request and one websocket command.
func fakeT3Server(t *testing.T, reply string, got *map[string]any) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/websocket-ticket", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"ticket":"a+b","expiresAt":"2030-01-01T00:00:00Z"}`)
	})
	mux.HandleFunc("GET /ws", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("wsTicket") != "a+b" || r.URL.Query().Get("orchestrationProtocol") != "2" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		conn, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		_, _ = buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n")
		_ = buffered.Flush()
		if err := json.Unmarshal(readClientFrame(t, buffered.Reader), got); err != nil {
			t.Error(err)
			return
		}
		if reply == "" {
			_, _ = io.Copy(io.Discard, conn)
			return
		}
		// A ping, then the reply split into two fragments.
		_, _ = conn.Write([]byte{0x89, 0})
		if strings.Contains(reply, "OTHER-FIRST") {
			other := `{"_tag":"Exit","requestId":"2","exit":{"_tag":"Failure","cause":[]}}`
			writeServerFrame(conn, 0x81, other)
		}
		half := len(reply) / 2
		writeServerFrame(conn, 0x01, reply[:half])
		writeServerFrame(conn, 0x80, reply[half:])
		_, _ = io.Copy(io.Discard, conn)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func readClientFrame(t *testing.T, r *bufio.Reader) []byte {
	t.Helper()
	var head [2]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		t.Error(err)
		return nil
	}
	if head[0] != 0x81 || head[1]&0x80 == 0 {
		t.Errorf("client frame head = %x", head)
	}
	length := int(head[1] & 0x7f)
	if length == 126 {
		var extended [2]byte
		_, _ = io.ReadFull(r, extended[:])
		length = int(binary.BigEndian.Uint16(extended[:]))
	}
	var mask [4]byte
	_, _ = io.ReadFull(r, mask[:])
	payload := make([]byte, length)
	_, _ = io.ReadFull(r, payload)
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return payload
}

func writeServerFrame(w io.Writer, first byte, payload string) {
	frame := []byte{first}
	if len(payload) < 126 {
		frame = append(frame, byte(len(payload)))
	} else {
		frame = binary.BigEndian.AppendUint16(append(frame, 126), uint16(len(payload)))
	}
	_, _ = w.Write(append(frame, payload...))
}

func archiverRunner(url string) *fakeRunner {
	return &fakeRunner{responses: []adapters.Result{
		{Stdout: []byte(`{"url":"` + url + `","connect":false}`)},
		{Stdout: []byte(`{"sessionId":"session-1","token":"secret-token"}`)},
		{},
	}}
}

func commandLines(runner *fakeRunner) []string {
	var lines []string
	for _, call := range runner.calls {
		lines = append(lines, call.Name+" "+strings.Join(call.Args, " "))
	}
	return lines
}

func TestT3ArchiverSendsArchiveAndRevokesSession(t *testing.T) {
	var request map[string]any
	server := fakeT3Server(t, `{"_tag":"Exit","requestId":"1","exit":{"_tag":"Success","value":{"sequence":4,"padding":"`+strings.Repeat("x", 200)+`"}}}`, &request)
	runner := archiverRunner(server.URL + "/mcp")
	archiver := T3Archiver{BaseDir: "/srv/t3", Runner: runner}
	if err := archiver.Archive(context.Background(), "thread-1"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"t3 mcp url --base-dir /srv/t3 --json",
		"t3 auth session issue --base-dir /srv/t3 --ttl 2m --scope orchestration:operate --label remontoire-archive --json",
		"t3 auth session revoke --base-dir /srv/t3 session-1",
	}
	if got := commandLines(runner); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands = %#v", got)
	}
	payload, _ := request["payload"].(map[string]any)
	if request["tag"] != "orchestration.dispatchCommand" || payload["type"] != "thread.archive" || payload["threadId"] != "thread-1" || payload["commandId"] == "" {
		t.Fatalf("request = %#v", request)
	}
}

func TestT3ArchiverReportsRefusalAndStillRevokes(t *testing.T) {
	var request map[string]any
	server := fakeT3Server(t, `{"_tag":"Exit","requestId":"1","exit":{"_tag":"Failure","cause":[{"_tag":"Fail","error":{"message":"thread is running"}}]}}`, &request)
	runner := archiverRunner(server.URL + "/mcp")
	err := T3Archiver{Runner: runner}.Archive(context.Background(), "thread-1")
	if err == nil || !strings.Contains(err.Error(), "thread is running") || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("err = %v", err)
	}
	if got := commandLines(runner); len(got) != 3 || got[2] != "t3 auth session revoke session-1" {
		t.Fatalf("commands = %#v", got)
	}
}

func TestT3ArchiverRefusesNonLoopbackServer(t *testing.T) {
	for _, url := range []string{"http://example.com:3773/mcp", "https://127.0.0.1:3773/mcp", "http://localhost/mcp", ""} {
		runner := archiverRunner(url)
		if err := (T3Archiver{Runner: runner}).Archive(context.Background(), "thread-1"); err == nil {
			t.Fatalf("%q accepted", url)
		}
		if len(runner.calls) != 1 {
			t.Fatalf("%q: a session was issued: %#v", url, commandLines(runner))
		}
	}
}

const archived = `{"_tag":"Exit","requestId":"1","exit":{"_tag":"Success"}}`

func wantRevoked(t *testing.T, runner *fakeRunner) {
	t.Helper()
	if got := commandLines(runner); len(got) != 3 || got[2] != "t3 auth session revoke session-1" {
		t.Fatalf("commands = %#v", got)
	}
}

func TestT3ArchiverIgnoresAnotherRequestsReply(t *testing.T) {
	var request map[string]any
	server := fakeT3Server(t, `{"_tag":"Exit","requestId":"1","exit":{"_tag":"Success","value":"OTHER-FIRST"}}`, &request)
	if err := (T3Archiver{Runner: archiverRunner(server.URL)}).Archive(context.Background(), "thread-1"); err != nil {
		t.Fatal(err)
	}
}

func TestT3ArchiverReportsDefect(t *testing.T) {
	for _, tag := range []string{"Defect", "ClientProtocolError"} {
		var request map[string]any
		server := fakeT3Server(t, `{"_tag":"`+tag+`","defect":"kaboom"}`, &request)
		runner := archiverRunner(server.URL)
		err := T3Archiver{Runner: runner}.Archive(context.Background(), "thread-1")
		if err == nil || !strings.Contains(err.Error(), "kaboom") {
			t.Fatalf("%s: err = %v", tag, err)
		}
		wantRevoked(t, runner)
	}
}

func TestT3ArchiverStopsWhenCanceledAndStillRevokes(t *testing.T) {
	var request map[string]any
	server := fakeT3Server(t, "", &request)
	runner := archiverRunner(server.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)
	start := time.Now()
	err := T3Archiver{Runner: runner}.Archive(ctx, "thread-1")
	if !errors.Is(err, context.Canceled) || time.Since(start) > 5*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(start))
	}
	wantRevoked(t, runner)
}

func TestT3ArchiverRevokesWhenIssueFails(t *testing.T) {
	runner := archiverRunner("http://127.0.0.1:1/mcp")
	runner.errors = []error{nil, context.Canceled}
	err := T3Archiver{Runner: runner}.Archive(context.Background(), "thread-1")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	wantRevoked(t, runner)
}

func TestT3ArchiverRevokesWhenTheTicketIsRefused(t *testing.T) {
	var request map[string]any
	server := fakeT3Server(t, archived, &request)
	runner := archiverRunner(server.URL)
	runner.responses[1] = adapters.Result{Stdout: []byte(`{"sessionId":"session-1","token":"wrong-token"}`)}
	err := T3Archiver{Runner: runner}.Archive(context.Background(), "thread-1")
	if err == nil || strings.Contains(err.Error(), "wrong-token") {
		t.Fatalf("err = %v", err)
	}
	wantRevoked(t, runner)
}

func TestT3ArchiverKeepsStderrOutOfErrors(t *testing.T) {
	runner := archiverRunner("http://127.0.0.1:1/mcp")
	runner.errors = []error{nil, &adapters.CommandError{Name: "t3", ExitCode: 2, Stderr: "echoed secret-token"}}
	err := T3Archiver{Runner: runner}.Archive(context.Background(), "thread-1")
	if err == nil || strings.Contains(err.Error(), "secret-token") || !strings.Contains(err.Error(), "exited 2") {
		t.Fatalf("err = %v", err)
	}
	wantRevoked(t, runner)
}

func TestT3ArchiverSaysArchivedWhenOnlyTheRevokeFails(t *testing.T) {
	var request map[string]any
	server := fakeT3Server(t, archived, &request)
	runner := archiverRunner(server.URL)
	runner.errors = []error{nil, nil, errors.New("locked")}
	err := T3Archiver{Runner: runner}.Archive(context.Background(), "thread-1")
	if err == nil || !strings.Contains(err.Error(), "was archived") || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("err = %v", err)
	}
}

func TestT3ArchiverRefusesAWrongUpgrade(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/websocket-ticket", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ticket":"a+b"}`)
	})
	mux.HandleFunc("GET /ws", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Upgrade", "websocket")
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Sec-WebSocket-Accept", "wrong")
		w.WriteHeader(http.StatusSwitchingProtocols)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	runner := archiverRunner(server.URL)
	err := T3Archiver{Runner: runner}.Archive(context.Background(), "thread-1")
	if err == nil || !strings.Contains(err.Error(), "not a websocket upgrade") {
		t.Fatalf("err = %v", err)
	}
	wantRevoked(t, runner)
}

func TestRedactSecrets(t *testing.T) {
	cause := errors.New("Get http://127.0.0.1/ws?wsTicket=a%2Bb: tok a+b")
	err := redactSecrets(cause, "tok", "a+b", "a%2Bb", "")
	if got := err.Error(); strings.Contains(got, "tok") || strings.Contains(got, "a+b") || strings.Contains(got, "a%2Bb") {
		t.Fatalf("err = %s", got)
	}
	if !errors.Is(err, cause) {
		t.Fatal("lost the cause")
	}
}

func TestReadWebsocketMessageRejectsBadFrames(t *testing.T) {
	cases := map[string][]byte{
		"reserved bit":            {0xc1, 0},
		"masked":                  {0x81, 0x80},
		"binary":                  {0x82, 0},
		"reserved opcode":         {0x8b, 0},
		"stray continuation":      {0x80, 0},
		"text inside fragments":   {0x01, 0, 0x81, 0},
		"fragmented ping":         {0x09, 0},
		"oversized ping":          {0x89, 126, 0, 126},
		"oversized message":       {0x81, 127, 0, 0, 0, 0, 0xff, 0, 0, 0},
		"close":                   {0x88, 0},
		"endless pongs":           bytes.Repeat([]byte{0x8a, 0}, t3MaxArchiveFrames+1),
		"endless empty fragments": append([]byte{0x01, 0}, bytes.Repeat([]byte{0x00, 0}, t3MaxArchiveFrames)...),
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			frames := t3MaxArchiveFrames
			message, err := readWebsocketMessage(bytes.NewReader(input), io.Discard, &frames)
			if err == nil || errors.Is(err, io.EOF) {
				t.Fatalf("message = %q, err = %v", message, err)
			}
		})
	}
}
