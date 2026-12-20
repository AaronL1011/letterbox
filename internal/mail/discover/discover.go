// Package discover resolves IMAP and SMTP server settings from an email address
// using a bounded, TLS-only 3-step cascade:
//  1. RFC 6186 DNS SRV records (_imaps, _imap, _submissions, _submission)
//  2. SSRF-safe HTTPS Thunderbird Autoconfig XML
//  3. DNS MX provider fingerprinting (also enriches provider capability defaults)
package discover

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	TLSImplicit = "tls"
	TLSStartTLS = "starttls"

	defaultTimeout = 3 * time.Second
	maxXMLBytes    = 64 * 1024
)

// Endpoint describes a discovered mail server endpoint.
type Endpoint struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	TLS  string `json:"tls"` // tls | starttls
}

// Result contains everything discovered from an email address's domain.
type Result struct {
	Email          string   `json:"email"`
	Domain         string   `json:"domain"`
	Username       string   `json:"username"`
	Provider       string   `json:"provider"`
	Source         string   `json:"source"` // srv | autoconfig | mx | srv+mx | none
	Note           string   `json:"note"`
	IMAP           Endpoint `json:"imap"`
	SMTP           Endpoint `json:"smtp"`
	AppendSent     bool     `json:"append_sent"`
	ArchiveMailbox string   `json:"archive_mailbox"`
	SentMailbox    string   `json:"sent_mailbox"`
	Found          bool     `json:"found"`
}

// Resolver abstracts DNS lookups for deterministic testing.
type Resolver interface {
	LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// Service performs automatic mail server discovery.
type Service struct {
	Resolver Resolver
	Client   *http.Client
	Timeout  time.Duration
}

// New creates a discovery service backed by the system resolver and an SSRF-safe HTTPS client.
func New() *Service {
	res := net.DefaultResolver
	return &Service{
		Resolver: res,
		Client:   newSafeHTTPClient(res),
		Timeout:  defaultTimeout,
	}
}

// Lookup resolves IMAP/SMTP endpoints and provider defaults for an email address.
// Credentials are never transmitted; only the email/domain is inspected.
func (s *Service) Lookup(ctx context.Context, email string) (Result, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	local, domain, ok := splitEmail(email)
	if !ok {
		return Result{}, errors.New("enter a valid email address")
	}

	timeout := s.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res := Result{
		Email:          email,
		Domain:         domain,
		Username:       email,
		Source:         "none",
		AppendSent:     true, // safe default until provider says otherwise
		ArchiveMailbox: "Archive",
		SentMailbox:    "Sent",
	}

	resolver := s.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}

	// Step 1: RFC 6186 DNS SRV records.
	srvIMAP := lookupSRVEndpoint(ctx, resolver, domain, "imaps", TLSImplicit)
	if srvIMAP.Host == "" {
		srvIMAP = lookupSRVEndpoint(ctx, resolver, domain, "imap", TLSStartTLS)
	}
	srvSMTP := lookupSRVEndpoint(ctx, resolver, domain, "submissions", TLSImplicit)
	if srvSMTP.Host == "" {
		srvSMTP = lookupSRVEndpoint(ctx, resolver, domain, "submission", TLSStartTLS)
	}
	if srvIMAP.Host != "" {
		res.IMAP = srvIMAP
	}
	if srvSMTP.Host != "" {
		res.SMTP = srvSMTP
	}
	if srvIMAP.Host != "" || srvSMTP.Host != "" {
		res.Source = "srv"
	}

	// Step 2: HTTPS Autoconfig XML (only if SRV didn't resolve both endpoints).
	if res.IMAP.Host == "" || res.SMTP.Host == "" {
		if ac, ok := s.lookupAutoconfig(ctx, email, local, domain); ok {
			if res.IMAP.Host == "" && ac.IMAP.Host != "" {
				res.IMAP = ac.IMAP
			}
			if res.SMTP.Host == "" && ac.SMTP.Host != "" {
				res.SMTP = ac.SMTP
			}
			if ac.Username != "" {
				res.Username = ac.Username
			}
			if ac.Provider != "" {
				res.Provider = ac.Provider
			}
			if res.Source == "none" {
				res.Source = "autoconfig"
			} else if res.Source == "srv" {
				res.Source = "srv+autoconfig"
			}
		}
	}

	// Step 3: DNS MX provider matching (fills gaps and enriches provider capabilities).
	if p, ok := lookupMXProvider(ctx, resolver, domain); ok {
		res.Provider = p.name
		res.AppendSent = p.appendSent
		if p.archiveMailbox != "" {
			res.ArchiveMailbox = p.archiveMailbox
		}
		if p.sentMailbox != "" {
			res.SentMailbox = p.sentMailbox
		}
		if p.note != "" {
			res.Note = p.note
		}
		filledFromMX := false
		if res.IMAP.Host == "" && p.imap.Host != "" {
			res.IMAP = p.imap
			filledFromMX = true
		}
		if res.SMTP.Host == "" && p.smtp.Host != "" {
			res.SMTP = p.smtp
			filledFromMX = true
		}
		if filledFromMX {
			if res.Source == "none" {
				res.Source = "mx"
			} else if !strings.Contains(res.Source, "mx") {
				res.Source += "+mx"
			}
		}
	}

	// Also match known hostnames returned by SRV/Autoconfig for capability enrichment.
	if res.Provider == "" && res.IMAP.Host != "" {
		if p, ok := matchHostProvider(res.IMAP.Host); ok {
			res.Provider = p.name
			res.AppendSent = p.appendSent
			if p.archiveMailbox != "" {
				res.ArchiveMailbox = p.archiveMailbox
			}
			if p.sentMailbox != "" {
				res.SentMailbox = p.sentMailbox
			}
		}
	}

	res.Found = res.IMAP.Host != "" && res.SMTP.Host != ""
	if res.Note == "" {
		switch {
		case res.Found && res.Provider != "":
			res.Note = fmt.Sprintf("Detected %s settings for %s.", res.Provider, domain)
		case res.Found:
			res.Note = fmt.Sprintf("Found mail servers for %s via DNS.", domain)
		default:
			res.Note = fmt.Sprintf("Couldn't detect servers automatically for %s. Enter your IMAP and SMTP details below.", domain)
		}
	}

	return res, nil
}

func splitEmail(email string) (local, domain string, ok bool) {
	at := strings.LastIndexByte(email, '@')
	if at <= 0 || at >= len(email)-1 {
		return "", "", false
	}
	local = email[:at]
	domain = strings.TrimSuffix(email[at+1:], ".")
	if domain == "" || !strings.Contains(domain, ".") || strings.ContainsAny(domain, " \t\r\n/@") {
		return "", "", false
	}
	return local, domain, true
}

func lookupSRVEndpoint(ctx context.Context, resolver Resolver, domain, service, tlsMode string) Endpoint {
	_, addrs, err := resolver.LookupSRV(ctx, service, "tcp", domain)
	if err != nil || len(addrs) == 0 {
		return Endpoint{}
	}
	for _, a := range addrs {
		host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(a.Target)), ".")
		// RFC 6186: "." target explicitly indicates service not offered.
		if host == "" || host == "." || a.Port == 0 {
			continue
		}
		if !isSafeHostname(host) {
			continue
		}
		return Endpoint{
			Host: host,
			Port: int(a.Port),
			TLS:  tlsMode,
		}
	}
	return Endpoint{}
}

// --- Step 2: Thunderbird / Mozilla Autoconfig XML ---

type xmlClientConfig struct {
	EmailProvider struct {
		DisplayName     string      `xml:"displayName"`
		IncomingServers []xmlServer `xml:"incomingServer"`
		OutgoingServers []xmlServer `xml:"outgoingServer"`
	} `xml:"emailProvider"`
}

type xmlServer struct {
	Type       string `xml:"type,attr"`
	Hostname   string `xml:"hostname"`
	Port       int    `xml:"port"`
	SocketType string `xml:"socketType"`
	Username   string `xml:"username"`
}

type autoconfigResult struct {
	Provider string
	Username string
	IMAP     Endpoint
	SMTP     Endpoint
}

func (s *Service) lookupAutoconfig(ctx context.Context, email, local, domain string) (autoconfigResult, bool) {
	client := s.Client
	if client == nil {
		client = newSafeHTTPClient(s.Resolver)
	}
	candidates := []string{
		fmt.Sprintf("https://autoconfig.%s/mail/config-v1.1.xml?emailaddress=%s", domain, url.QueryEscape(email)),
		fmt.Sprintf("https://%s/.well-known/autoconfig/mail/config-v1.1.xml", domain),
	}
	for _, u := range candidates {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			continue
		}
		req.Header.Set("Accept", "application/xml, text/xml;q=0.9")
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxXMLBytes+1))
		_ = resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK || len(body) > maxXMLBytes {
			continue
		}
		parsed, ok := parseAutoconfigXML(body, email, local, domain)
		if ok {
			return parsed, true
		}
	}
	return autoconfigResult{}, false
}

func parseAutoconfigXML(data []byte, email, local, domain string) (autoconfigResult, bool) {
	var cfg xmlClientConfig
	if err := xml.Unmarshal(data, &cfg); err != nil {
		return autoconfigResult{}, false
	}
	var out autoconfigResult
	out.Provider = strings.TrimSpace(cfg.EmailProvider.DisplayName)

	out.IMAP, out.Username = pickServer(cfg.EmailProvider.IncomingServers, "imap", email, local, domain)
	var smtpUser string
	out.SMTP, smtpUser = pickServer(cfg.EmailProvider.OutgoingServers, "smtp", email, local, domain)
	if out.Username == "" {
		out.Username = smtpUser
	}
	return out, out.IMAP.Host != "" || out.SMTP.Host != ""
}

func pickServer(servers []xmlServer, wantType, email, local, domain string) (Endpoint, string) {
	// Prefer implicit TLS (SSL) over STARTTLS; strictly reject plain/unknown socket types.
	var starttls Endpoint
	var starttlsUser string
	for _, srv := range servers {
		if !strings.EqualFold(strings.TrimSpace(srv.Type), wantType) {
			continue
		}
		host := strings.ToLower(strings.TrimSpace(srv.Hostname))
		if !isSafeHostname(host) || srv.Port <= 0 || srv.Port > 65535 {
			continue
		}
		user := expandUsername(srv.Username, email, local, domain)
		switch strings.ToUpper(strings.TrimSpace(srv.SocketType)) {
		case "SSL", "TLS":
			return Endpoint{Host: host, Port: srv.Port, TLS: TLSImplicit}, user
		case "STARTTLS":
			if starttls.Host == "" {
				starttls = Endpoint{Host: host, Port: srv.Port, TLS: TLSStartTLS}
				starttlsUser = user
			}
		}
	}
	return starttls, starttlsUser
}

func expandUsername(tpl, email, local, domain string) string {
	tpl = strings.TrimSpace(tpl)
	if tpl == "" {
		return ""
	}
	r := strings.NewReplacer(
		"%EMAILADDRESS%", email,
		"%EMAILLOCALPART%", local,
		"%EMAILDOMAIN%", domain,
	)
	return r.Replace(tpl)
}

// --- Step 3: DNS MX provider table ---

type providerProfile struct {
	name           string
	mxSuffixes     []string
	imap           Endpoint
	smtp           Endpoint
	appendSent     bool
	archiveMailbox string
	sentMailbox    string
	note           string
}

var knownProviders = []providerProfile{
	{
		name:           "Migadu",
		mxSuffixes:     []string{"migadu.com"},
		imap:           Endpoint{Host: "imap.migadu.com", Port: 993, TLS: TLSImplicit},
		smtp:           Endpoint{Host: "smtp.migadu.com", Port: 465, TLS: TLSImplicit},
		appendSent:     true, // Migadu SMTP does not auto-copy submitted messages to Sent
		archiveMailbox: "Archive",
		sentMailbox:    "Sent",
	},
	{
		name:           "Fastmail",
		mxSuffixes:     []string{"messagingengine.com", "fastmail.com"},
		imap:           Endpoint{Host: "imap.fastmail.com", Port: 993, TLS: TLSImplicit},
		smtp:           Endpoint{Host: "smtp.fastmail.com", Port: 465, TLS: TLSImplicit},
		appendSent:     false,
		archiveMailbox: "Archive",
		sentMailbox:    "Sent",
	},
	{
		name:           "Purelymail",
		mxSuffixes:     []string{"purelymail.com"},
		imap:           Endpoint{Host: "imap.purelymail.com", Port: 993, TLS: TLSImplicit},
		smtp:           Endpoint{Host: "smtp.purelymail.com", Port: 465, TLS: TLSImplicit},
		appendSent:     true,
		archiveMailbox: "Archive",
		sentMailbox:    "Sent",
	},
	{
		name:           "Mailbox.org",
		mxSuffixes:     []string{"mailbox.org"},
		imap:           Endpoint{Host: "imap.mailbox.org", Port: 993, TLS: TLSImplicit},
		smtp:           Endpoint{Host: "smtp.mailbox.org", Port: 465, TLS: TLSImplicit},
		appendSent:     true,
		archiveMailbox: "Archive",
		sentMailbox:    "Sent",
	},
	{
		name:           "Posteo",
		mxSuffixes:     []string{"posteo.de"},
		imap:           Endpoint{Host: "posteo.de", Port: 993, TLS: TLSImplicit},
		smtp:           Endpoint{Host: "posteo.de", Port: 465, TLS: TLSImplicit},
		appendSent:     true,
		archiveMailbox: "Archive",
		sentMailbox:    "Sent",
	},
	{
		name:           "iCloud Mail",
		mxSuffixes:     []string{"icloud.com", "mail.icloud.com"},
		imap:           Endpoint{Host: "imap.mail.me.com", Port: 993, TLS: TLSImplicit},
		smtp:           Endpoint{Host: "smtp.mail.me.com", Port: 587, TLS: TLSStartTLS},
		appendSent:     false,
		archiveMailbox: "Archive",
		sentMailbox:    "Sent Messages",
		note:           "Detected iCloud Mail. Use an app-specific password from appleid.apple.com.",
	},
	{
		name:           "Zoho Mail",
		mxSuffixes:     []string{"zoho.com"},
		imap:           Endpoint{Host: "imap.zoho.com", Port: 993, TLS: TLSImplicit},
		smtp:           Endpoint{Host: "smtp.zoho.com", Port: 465, TLS: TLSImplicit},
		appendSent:     false,
		archiveMailbox: "Archive",
		sentMailbox:    "Sent",
	},
	{
		name:           "Zoho Mail (EU)",
		mxSuffixes:     []string{"zoho.eu"},
		imap:           Endpoint{Host: "imap.zoho.eu", Port: 993, TLS: TLSImplicit},
		smtp:           Endpoint{Host: "smtp.zoho.eu", Port: 465, TLS: TLSImplicit},
		appendSent:     false,
		archiveMailbox: "Archive",
		sentMailbox:    "Sent",
	},
	{
		name:           "Zoho Mail (AU)",
		mxSuffixes:     []string{"zoho.com.au"},
		imap:           Endpoint{Host: "imap.zoho.com.au", Port: 993, TLS: TLSImplicit},
		smtp:           Endpoint{Host: "smtp.zoho.com.au", Port: 465, TLS: TLSImplicit},
		appendSent:     false,
		archiveMailbox: "Archive",
		sentMailbox:    "Sent",
	},
	{
		name:       "Proton Mail",
		mxSuffixes: []string{"protonmail.ch"},
		appendSent: false,
		note:       "This domain uses Proton Mail, which requires Proton Mail Bridge running locally for IMAP/SMTP.",
	},
}

func lookupMXProvider(ctx context.Context, resolver Resolver, domain string) (providerProfile, bool) {
	mxs, err := resolver.LookupMX(ctx, domain)
	if err != nil || len(mxs) == 0 {
		return providerProfile{}, false
	}
	for _, mx := range mxs {
		host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(mx.Host)), ".")
		if p, ok := matchMXHost(host); ok {
			return p, true
		}
	}
	return providerProfile{}, false
}

func matchMXHost(host string) (providerProfile, bool) {
	for _, p := range knownProviders {
		for _, suffix := range p.mxSuffixes {
			if host == suffix || strings.HasSuffix(host, "."+suffix) {
				return p, true
			}
		}
	}
	return providerProfile{}, false
}

func matchHostProvider(host string) (providerProfile, bool) {
	host = strings.ToLower(strings.TrimSpace(host))
	for _, p := range knownProviders {
		if strings.EqualFold(p.imap.Host, host) || strings.EqualFold(p.smtp.Host, host) {
			return p, true
		}
	}
	return matchMXHost(host)
}

// --- SSRF protection for HTTPS Autoconfig fetches ---

func newSafeHTTPClient(resolver Resolver) *http.Client {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := resolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			var safeIP net.IP
			for _, ipAddr := range ips {
				if parsed, ok := netip.AddrFromSlice(ipAddr.IP); ok && isSafePublicIP(parsed.Unmap()) {
					safeIP = ipAddr.IP
					break
				}
			}
			if safeIP == nil {
				return nil, errors.New("autoconfig blocked: resolved to non-public IP")
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(safeIP.String(), port))
		},
		TLSHandshakeTimeout: 2 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   2500 * time.Millisecond,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 2 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "https" {
				return errors.New("autoconfig redirect must stay on https")
			}
			return nil
		},
	}
}

func isSafePublicIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() ||
		ip.IsInterfaceLocalMulticast() {
		return false
	}
	// Block CGNAT 100.64.0.0/10 and 0.0.0.0/8.
	if ip.Is4() {
		b := ip.As4()
		if b[0] == 0 || (b[0] == 100 && b[1] >= 64 && b[1] <= 127) {
			return false
		}
	}
	return true
}

func isSafeHostname(host string) bool {
	if host == "" || len(host) > 253 || strings.ContainsAny(host, " \t\r\n/:@") {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return isSafePublicIP(ip.Unmap())
	}
	return strings.Contains(host, ".")
}
