package mimeparse

import (
	"strings"
	"testing"
)

func TestParseMultipartWithCIDAndAttachment(t *testing.T) {
	raw := strings.Join([]string{
		"Delivered-To: airbnb@mail.aaronlewis.online",
		"Received: from smtp.airbnb.com by in.migadu.com for <airbnb@mail.aaronlewis.online>; Thu, 20 Mar 2026 09:00:00 +0000",
		"From: Airbnb <automated@airbnb.com>",
		"To: Aaron <airbnb@mail.aaronlewis.online>",
		"Subject: =?UTF-8?Q?Reservation_confirmed_=E2=80=94_Kyoto?=",
		"Message-ID: <res-123@airbnb.com>",
		"Date: Thu, 20 Mar 2026 09:00:00 +0000",
		"MIME-Version: 1.0",
		"Content-Type: multipart/mixed; boundary=outer",
		"",
		"--outer",
		"Content-Type: multipart/alternative; boundary=alt",
		"",
		"--alt",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Your stay in Kyoto is confirmed.",
		"--alt",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<p>Your stay in <b>Kyoto</b> is confirmed. <img src=\"cid:logo1@airbnb.com\"></p>",
		"--alt--",
		"--outer",
		"Content-Type: image/png; name=\"logo.png\"",
		"Content-Disposition: inline; filename=\"logo.png\"",
		"Content-ID: <logo1@airbnb.com>",
		"Content-Transfer-Encoding: base64",
		"",
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=",
		"--outer",
		"Content-Type: application/pdf; name=\"itinerary.pdf\"",
		"Content-Disposition: attachment; filename=\"itinerary.pdf\"",
		"Content-Transfer-Encoding: base64",
		"",
		"JVBERi0xLjQK",
		"--outer--",
		"",
	}, "\r\n")

	p, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if p.MessageID != "res-123@airbnb.com" {
		t.Fatalf("MessageID = %q", p.MessageID)
	}
	if p.Subject != "Reservation confirmed — Kyoto" {
		t.Fatalf("Subject = %q", p.Subject)
	}
	if p.From.Email != "automated@airbnb.com" || p.From.Name != "Airbnb" {
		t.Fatalf("From = %+v", p.From)
	}
	if len(p.DeliveryEvidence) < 2 || p.DeliveryEvidence[0].Header != "Delivered-To" || p.DeliveryEvidence[0].Email != "airbnb@mail.aaronlewis.online" {
		t.Fatalf("unexpected DeliveryEvidence: %+v", p.DeliveryEvidence)
	}
	if !strings.Contains(p.TextBody, "Kyoto") || !strings.Contains(p.HTMLBody, "cid:logo1@airbnb.com") {
		t.Fatalf("missing bodies: text=%q html=%q", p.TextBody, p.HTMLBody)
	}
	if len(p.Attachments) != 2 {
		t.Fatalf("expected 2 attachments (1 inline CID + 1 PDF), got %d: %+v", len(p.Attachments), p.Attachments)
	}
	if p.Attachments[0].ContentID != "logo1@airbnb.com" || !p.Attachments[0].IsInline {
		t.Fatalf("unexpected inline part: %+v", p.Attachments[0])
	}
	if p.Attachments[1].Filename != "itinerary.pdf" || p.Attachments[1].IsInline {
		t.Fatalf("unexpected pdf attachment: %+v", p.Attachments[1])
	}
}
