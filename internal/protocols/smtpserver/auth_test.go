package smtpserver

import (
	"context"
	"fmt"
	"net/smtp"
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

// TestSMTP_Integration_Auth: a client that authenticates (over plain TCP,
// with any credentials) can send mail.
func TestSMTP_Integration_Auth(t *testing.T) {
	port := freePort(t)
	srv := New(&config.SMTPConfig{Enabled: true, Port: port, Domain: "test.local"}, nil, logger.New(100))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck
	waitForTCP(t, port, 2*time.Second)
	addr := fmt.Sprintf("127.0.0.1:%d", port)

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
