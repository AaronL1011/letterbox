package syncer

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"
)

// Use the real IMAP adapter. The fake server only allows SELECT: a stale
// generation or missing move capabilities must fail before *any* mutation.
func TestWritePreconditionsOnActualSelect(t *testing.T) {
	for _, test := range []struct {
		name     string
		read     bool
		validity uint32
	}{
		{"stale read", true, 9},
		{"stale move", false, 9},
		{"no MOVE or UIDPLUS", false, 10},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer func() { _ = server.Close() }()
			if err := server.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				defer func() { _ = server.Close() }()
				if _, err := fmt.Fprint(server, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n"); err != nil {
					done <- err
					return
				}
				scanner := bufio.NewScanner(server)
				for scanner.Scan() {
					tag, command, _ := strings.Cut(scanner.Text(), " ")
					if !strings.HasPrefix(command, "SELECT ") {
						done <- fmt.Errorf("unexpected command: %s", command)
						return
					}
					if _, err := fmt.Fprintf(server, "* 1 EXISTS\r\n* OK [UIDVALIDITY 10] generation\r\n%s OK [READ-WRITE] ready\r\n", tag); err != nil {
						done <- err
						return
					}
				}
				done <- scanner.Err()
			}()
			s := &imapSession{client: imapclient.New(client, nil)}
			var err error
			if test.read {
				err = s.SetSeen(t.Context(), "INBOX", test.validity, 1, true)
			} else {
				err = s.MoveMessage(t.Context(), "INBOX", test.validity, 1, "Archive", true)
			}
			_ = s.Close()
			if serverErr := <-done; serverErr != nil {
				t.Fatal(serverErr)
			}
			var permanent permanentMutationError
			if test.validity != 10 && !errors.Is(err, errUIDValidityChanged) {
				t.Fatalf("expected generation mismatch, got %v", err)
			}
			if test.validity == 10 && !errors.As(err, &permanent) {
				t.Fatalf("expected refusal of unsafe move, got %v", err)
			}
		})
	}
}

func TestIdleNotEnteredAfterMissedArrival(t *testing.T) {
	// An expunge and arrival while scanning Sent can leave EXISTS unchanged.
	s := &imapSession{canIdle: true, scanned: inboxCheckpoint{validity: 5, nextUID: 11, count: 3}, inbox: inboxCheckpoint{validity: 5, nextUID: 12, count: 3}}
	if err := s.Idle(t.Context(), time.Minute, nil); err != nil {
		t.Fatal(err)
	}
}
