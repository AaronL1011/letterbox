package discover

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

type fakeResolver struct {
	srvs map[string][]*net.SRV
	mxs  map[string][]*net.MX
	ips  map[string][]net.IPAddr
}

func (f *fakeResolver) LookupSRV(_ context.Context, service, proto, name string) (string, []*net.SRV, error) {
	key := "_" + service + "._" + proto + "." + name
	v, ok := f.srvs[key]
	if !ok {
		return "", nil, errors.New("not found")
	}
	return key, v, nil
}

func (f *fakeResolver) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	v, ok := f.mxs[name]
	if !ok {
		return nil, errors.New("not found")
	}
	return v, nil
}

func (f *fakeResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	v, ok := f.ips[host]
	if !ok {
		return nil, errors.New("not found")
	}
	return v, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestLookupMXMigadu(t *testing.T) {
	svc := &Service{
		Resolver: &fakeResolver{
			mxs: map[string][]*net.MX{
				"aaronlewis.online": {
					{Host: "aspmx1.migadu.com.", Pref: 10},
					{Host: "aspmx2.migadu.com.", Pref: 20},
				},
			},
		},
		Client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("no autoconfig")
		})},
	}

	res, err := svc.Lookup(context.Background(), "mail@aaronlewis.online")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Found {
		t.Fatalf("expected Found=true, got %+v", res)
	}
	if res.Provider != "Migadu" || res.Source != "mx" {
		t.Fatalf("provider/source = %q/%q", res.Provider, res.Source)
	}
	if res.IMAP.Host != "imap.migadu.com" || res.IMAP.Port != 993 || res.IMAP.TLS != TLSImplicit {
		t.Fatalf("unexpected IMAP: %+v", res.IMAP)
	}
	if res.SMTP.Host != "smtp.migadu.com" || res.SMTP.Port != 465 || res.SMTP.TLS != TLSImplicit {
		t.Fatalf("unexpected SMTP: %+v", res.SMTP)
	}
	if !res.AppendSent {
		t.Fatal("Migadu must default AppendSent=true")
	}
}

func TestLookupSRVWithMXCapabilityEnrichment(t *testing.T) {
	svc := &Service{
		Resolver: &fakeResolver{
			srvs: map[string][]*net.SRV{
				"_imaps._tcp.fast.example":       {{Target: "imap.fastmail.com.", Port: 993}},
				"_submissions._tcp.fast.example": {{Target: "smtp.fastmail.com.", Port: 465}},
			},
			mxs: map[string][]*net.MX{
				"fast.example": {{Host: "in1-smtp.messagingengine.com.", Pref: 10}},
			},
		},
	}

	res, err := svc.Lookup(context.Background(), "alex@fast.example")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Found || res.Source != "srv" {
		t.Fatalf("expected srv discovery, got %+v", res)
	}
	if res.Provider != "Fastmail" || res.AppendSent {
		t.Fatalf("expected Fastmail AppendSent=false, got provider=%q appendSent=%v", res.Provider, res.AppendSent)
	}
}

func TestLookupAutoconfigXMLAndRejectsPlaintext(t *testing.T) {
	xmlDoc := `<?xml version="1.0" encoding="UTF-8"?>
<clientConfig version="1.1">
  <emailProvider id="indie.example">
    <displayName>Indie Mail</displayName>
    <incomingServer type="imap">
      <hostname>mail.indie.example</hostname>
      <port>143</port>
      <socketType>plain</socketType>
      <username>%EMAILADDRESS%</username>
    </incomingServer>
    <incomingServer type="imap">
      <hostname>mail.indie.example</hostname>
      <port>993</port>
      <socketType>SSL</socketType>
      <username>%EMAILADDRESS%</username>
    </incomingServer>
    <outgoingServer type="smtp">
      <hostname>mail.indie.example</hostname>
      <port>587</port>
      <socketType>STARTTLS</socketType>
      <username>%EMAILADDRESS%</username>
    </outgoingServer>
  </emailProvider>
</clientConfig>`

	svc := &Service{
		Resolver: &fakeResolver{},
		Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasPrefix(r.URL.String(), "https://autoconfig.indie.example/") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(xmlDoc)),
				}, nil
			}
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
		})},
	}

	res, err := svc.Lookup(context.Background(), "sam@indie.example")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Found || res.Source != "autoconfig" {
		t.Fatalf("expected autoconfig, got %+v", res)
	}
	if res.IMAP.Port != 993 || res.IMAP.TLS != TLSImplicit {
		t.Fatalf("expected SSL IMAP (ignoring plain), got %+v", res.IMAP)
	}
	if res.SMTP.Port != 587 || res.SMTP.TLS != TLSStartTLS {
		t.Fatalf("expected STARTTLS SMTP, got %+v", res.SMTP)
	}
	if res.Provider != "Indie Mail" {
		t.Fatalf("provider = %q", res.Provider)
	}
}

func TestSSRFBlocksPrivateIPs(t *testing.T) {
	blocked := []string{"127.0.0.1", "10.0.0.5", "169.254.169.254", "192.168.1.1", "100.64.0.1", "::1", "fe80::1", "fc00::1"}
	for _, s := range blocked {
		ip := netip.MustParseAddr(s)
		if isSafePublicIP(ip) {
			t.Errorf("expected %s to be blocked", s)
		}
	}
	if !isSafePublicIP(netip.MustParseAddr("93.184.216.34")) {
		t.Error("expected public IP to be allowed")
	}
}
