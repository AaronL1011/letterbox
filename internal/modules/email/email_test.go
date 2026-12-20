package email

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/mail"
	"net/url"
	"strings"
	"testing"
	"time"

	appmail "github.com/aaronl1011/letterbox/internal/platform/mail"
)

func TestBuildIsValidMIME(t *testing.T) {
	from := mail.Address{Name: "App", Address: "noreply@app.test"}
	to := mail.Address{Address: "ada@x.test"}
	raw, err := Build(from, to, appmail.Message{Subject: "Sign in — ✓", Text: "Hi\nhttps://app.test/x", HTML: "<p>Hi</p>"}, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	msg, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	subj, _ := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if subj != "Sign in — ✓" || msg.Header.Get("To") != "<ada@x.test>" {
		t.Fatalf("headers: subject %q to %q", subj, msg.Header.Get("To"))
	}
	mt, params, _ := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if mt != "multipart/alternative" {
		t.Fatalf("content type %s", mt)
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	var types []string
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(p) // multipart decodes quoted-printable
		types = append(types, p.Header.Get("Content-Type")+"="+string(body))
	}
	if len(types) != 2 || !strings.Contains(types[0], "https://app.test/x") || !strings.Contains(types[1], "<p>Hi</p>") {
		t.Fatalf("parts: %q", types)
	}
}

func TestSMTPDelivers(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	got := make(chan string, 1)
	go fakeSMTP(ln, got)

	u, _ := url.Parse("smtp://user:secret@" + ln.Addr().String())
	s := &SMTP{URL: u, From: mail.Address{Address: "noreply@app.test"}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Send(ctx, appmail.Message{To: "ada@x.test", Subject: "Hello", Text: "body"}); err != nil {
		t.Fatal(err)
	}
	transcript := <-got
	for _, want := range []string{"AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00user\x00secret")), "MAIL FROM:<noreply@app.test>", "RCPT TO:<ada@x.test>", "Subject: Hello"} {
		if !strings.Contains(transcript, want) {
			t.Fatalf("transcript lacks %q:\n%s", want, transcript)
		}
	}
}

// fakeSMTP speaks just enough SMTP for one message.
func fakeSMTP(ln net.Listener, got chan<- string) {
	c, err := ln.Accept()
	if err != nil {
		return
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(c)
	var log strings.Builder
	say := func(s string) { _, _ = io.WriteString(c, s+"\r\n") }
	say("220 fake ESMTP")
	inData := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			got <- log.String()
			return
		}
		log.WriteString(line)
		cmd := strings.TrimRight(line, "\r\n")
		switch {
		case inData:
			if cmd == "." {
				inData = false
				say("250 queued")
			}
		case strings.HasPrefix(cmd, "EHLO"):
			say("250-fake")
			say("250 AUTH PLAIN")
		case strings.HasPrefix(cmd, "AUTH"):
			say("235 ok")
		case strings.HasPrefix(cmd, "MAIL"), strings.HasPrefix(cmd, "RCPT"):
			say("250 ok")
		case cmd == "DATA":
			inData = true
			say("354 go")
		case cmd == "QUIT":
			say("221 bye")
			got <- log.String()
			return
		default:
			say("250 ok")
		}
	}
}

func TestMailboxNewestFirstAndBounded(t *testing.T) {
	b := NewMailbox(2)
	for _, s := range []string{"a", "b", "c"} {
		_ = b.Send(context.Background(), appmail.Message{To: "x@y.z", Subject: s})
	}
	m := b.Messages("X@Y.Z")
	if len(m) != 2 || m[0].Subj != "c" || m[1].Subj != "b" {
		t.Fatalf("got %+v", m)
	}
}

func TestLinkify(t *testing.T) {
	p := linkify("Open https://a.test/x?t=1 now")
	if len(p) != 3 || !p[1].link || p[1].s != "https://a.test/x?t=1" {
		t.Fatalf("%+v", p)
	}
}
