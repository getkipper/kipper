package mail

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptedServer handles one SMTP session. The replies map overrides responses
// by command name, with "." marking the end of the message. An empty reply
// closes the connection.
func scriptedServer(t *testing.T, replies map[string]string) Config {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.Write([]byte("220 mail.example.com ESMTP\r\n"))
		lines := bufio.NewScanner(conn)
		inData := false
		for lines.Scan() {
			line := lines.Text()
			if inData && line != "." {
				continue
			}
			command, _, _ := strings.Cut(line, " ")
			reply, scripted := replies[command]
			switch {
			case scripted:
			case command == "DATA":
				reply = "354 go ahead"
			default:
				reply = "250 ok"
			}
			if reply == "" {
				return
			}
			inData = strings.HasPrefix(reply, "354")
			_, _ = conn.Write([]byte(reply + "\r\n"))
		}
	}()
	host, port := splitHostPort(t, ln.Addr().String())
	return Config{Host: host, Port: port, From: "kipper@example.com"}
}

func sendTo(cfg Config) error {
	return Send(context.Background(), cfg, "ops@example.com", "subject", "<p>body</p>")
}

func TestSendSucceedsOnceTheServerTookTheMessage(t *testing.T) {
	assert.NoError(t, sendTo(scriptedServer(t, map[string]string{"QUIT": ""})),
		"the server accepted the message, so a broken goodbye must not cause a second one")
}

func TestCanRetry(t *testing.T) {
	for name, tc := range map[string]struct {
		replies map[string]string
		want    bool
	}{
		"temporary refusal of the recipient": {map[string]string{"RCPT": "450 try later"}, true},
		"permanent refusal of the recipient": {map[string]string{"RCPT": "550 no such user"}, false},
		"temporary refusal of the message":   {map[string]string{".": "451 try later"}, true},
		"no answer after the message":        {map[string]string{".": ""}, false},
		"connection lost before the message": {map[string]string{"RCPT": ""}, true},
	} {
		t.Run(name, func(t *testing.T) {
			err := sendTo(scriptedServer(t, tc.replies))
			require.Error(t, err)
			assert.Equal(t, tc.want, CanRetry(err), err)
		})
	}
}

func TestLogTextLeavesOutWhatTheServerSaid(t *testing.T) {
	err := sendTo(scriptedServer(t, map[string]string{"RCPT": "550 <ops@example.com> is unknown"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ops@example.com", "the test needs a reply that names the recipient")
	assert.Equal(t, "SMTP RCPT: the mail server answered 550", LogText(err))

	err = sendTo(scriptedServer(t, map[string]string{"RCPT": "ops@example.com is unknown"}))
	require.Error(t, err)
	assert.NotContains(t, LogText(err), "ops@example.com")
}
