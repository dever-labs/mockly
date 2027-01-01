package smtpserver

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/smtp"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
)

// loginAuth is a client for the LOGIN mechanism, which net/smtp lacks. With
// initial set, it sends the username as the initial response.
type loginAuth struct {
	username, password string
	initial            bool
}

func (a *loginAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	if a.initial {
		return "LOGIN", []byte(a.username), nil
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch string(fromServer) {
	case "Username:":
		return []byte(a.username), nil
	case "Password:":
		return []byte(a.password), nil
	}
	return nil, fmt.Errorf("unexpected LOGIN challenge %q", fromServer)
}

// startAuthServer starts a server and returns its address.
func startAuthServer(t *testing.T) (*Server, string) {
	t.Helper()
	port := freePort(t)
	srv := New(&config.SMTPConfig{Enabled: true, Port: port, Domain: "test.local"}, nil, logger.New(100))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck
	waitForTCP(t, port, 2*time.Second)
	return srv, fmt.Sprintf("127.0.0.1:%d", port)
}

// TestSMTP_Integration_Auth: a client that authenticates (over plain TCP,
// with any credentials) can send mail.
func TestSMTP_Integration_Auth(t *testing.T) {
	srv, addr := startAuthServer(t)

	auths := map[string]smtp.Auth{
		"PLAIN":                    smtp.PlainAuth("", "anyone", "whatever", "127.0.0.1"),
		"LOGIN":                    &loginAuth{username: "anyone", password: "whatever"},
		"LOGIN (initial response)": &loginAuth{username: "anyone", password: "whatever", initial: true},
	}
	for name, auth := range auths {
		t.Run(name, func(t *testing.T) {
			srv.GetInbox().Clear()
			if err := smtp.SendMail(addr, auth, "alice@example.com", []string{"bob@example.com"}, []byte("Subject: Hi\r\n\r\nbody")); err != nil {
				t.Fatalf("SendMail: %v", err)
			}
			if n := len(srv.GetInbox().All()); n != 1 {
				t.Fatalf("inbox has %d emails, want 1", n)
			}
		})
	}
}

// rawSMTP is a line-level SMTP client for driving AUTH exchanges that
// net/smtp cannot produce.
type rawSMTP struct {
	t *testing.T
	c *textproto.Conn
}

func dialRawSMTP(t *testing.T, addr string) *rawSMTP {
	t.Helper()
	c, err := textproto.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	r := &rawSMTP{t: t, c: c}
	r.expect(220)
	return r
}

// cmd sends a line and returns the reply's code and (joined) message.
func (r *rawSMTP) cmd(line string) (int, string) {
	r.t.Helper()
	if err := r.c.PrintfLine("%s", line); err != nil {
		r.t.Fatalf("send %q: %v", line, err)
	}
	code, msg, err := r.c.ReadResponse(0)
	if err != nil && code == 0 {
		r.t.Fatalf("reply to %q: %v", line, err)
	}
	return code, msg
}

func (r *rawSMTP) expect(want int) string {
	r.t.Helper()
	code, msg, err := r.c.ReadResponse(want)
	if err != nil {
		r.t.Fatalf("want %d: got %d %q (%v)", want, code, msg, err)
	}
	return msg
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestSMTP_Auth_Protocol(t *testing.T) {
	_, addr := startAuthServer(t)

	t.Run("EHLO advertises AUTH PLAIN LOGIN", func(t *testing.T) {
		r := dialRawSMTP(t, addr)
		code, msg := r.cmd("EHLO client.test")
		if code != 250 || !strings.Contains(msg, "AUTH PLAIN LOGIN") {
			t.Fatalf("EHLO: %d %q, want 250 listing AUTH PLAIN LOGIN", code, msg)
		}
	})

	t.Run("AUTH before EHLO", func(t *testing.T) {
		r := dialRawSMTP(t, addr)
		if code, msg := r.cmd("AUTH PLAIN " + b64("\x00u\x00p")); code != 502 {
			t.Fatalf("got %d %q, want 502", code, msg)
		}
	})

	cases := []struct {
		name  string
		lines []string // the last line's reply is checked
		want  int
	}{
		{"unknown mechanism", []string{"AUTH CRAM-MD5"}, 504},
		{"cancelled with *", []string{"AUTH LOGIN", "*"}, 501},
		{"bad base64 initial response", []string{"AUTH PLAIN !!!notbase64"}, 454},
		{"bad base64 continuation", []string{"AUTH LOGIN", "!!!notbase64"}, 454},
		{"malformed PLAIN", []string{"AUTH PLAIN " + b64("no-nul-separators")}, 454},
		{"PLAIN without initial response", []string{"AUTH PLAIN", b64("\x00u\x00p")}, 235},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := dialRawSMTP(t, addr)
			r.cmd("EHLO client.test")
			var code int
			var msg string
			for i, line := range tc.lines {
				code, msg = r.cmd(line)
				if i < len(tc.lines)-1 && code != 334 {
					t.Fatalf("%q: got %d %q, want a 334 continuation", line, code, msg)
				}
			}
			if code != tc.want {
				t.Fatalf("got %d %q, want %d", code, msg, tc.want)
			}
			// A failed AUTH leaves the session usable: mail can still be sent.
			if tc.want != 235 {
				if code, msg := r.cmd("MAIL FROM:<a@example.com>"); code != 250 {
					t.Fatalf("MAIL after failed AUTH: %d %q", code, msg)
				}
			}
		})
	}
}
