package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"syscall"
	"time"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
	"github.com/Gwakko/ticket-triage/internal/usecase/webhookaddr"
)

// Limits of 03 section 10.2.
const (
	// MaxResponseBytes is how much of the answer is read; the rest is dropped and the body is never stored.
	MaxResponseBytes = 64 << 10
	// MaxResponseHeaderBytes limits the answer headers.
	MaxResponseHeaderBytes = 16 << 10
	// UserAgent is sent with every request.
	UserAgent = "ticket-triage-webhook/1"
	// SignatureVersion prefixes the signature.
	SignatureVersion = "v1"

	maxHandshake = 10 * time.Second
)

// Recipient is the sender's view of a recipient of webhooks.json. Secret is the HMAC key, read by
// internal/config and passed explicitly by the composition root; it never appears in errors or logs.
type Recipient struct {
	ID           string
	URL          string
	Secret       []byte
	Timeout      time.Duration
	MaxBodyBytes int
	// AllowPrivate is allow_private_network of the recipient.
	AllowPrivate bool
}

// String hides the secret and the URL (which may carry a token in its path).
func (r Recipient) String() string { return "recipient " + r.ID }

// GoString implements fmt.GoStringer.
func (r Recipient) GoString() string { return r.String() }

// SenderConfig configures a Sender.
type SenderConfig struct {
	Recipients []Recipient
	// AllowPrivate is TT_WEBHOOK_ALLOW_PRIVATE. A recipient may reach private addresses only when
	// this and its own AllowPrivate are both true.
	AllowPrivate bool
	// LookupHost resolves a host name; nil means the system resolver. Tests replace it to prove that the
	// address of the connection, not the name, is checked.
	LookupHost func(ctx context.Context, host string) ([]netip.Addr, error)
	// TLSConfig is the client TLS configuration of every recipient; nil means the defaults (tests).
	TLSConfig *tls.Config
}

// Sender sends signed webhook requests. It implements port.WebhookSender.
type Sender struct {
	clients map[string]*recipientClient
}

var _ port.WebhookSender = (*Sender)(nil)

type recipientClient struct {
	rec    Recipient
	client *http.Client
}

// errBlocked marks a connection to a forbidden address.
var errBlocked = errors.New("webhook: address not allowed")

// NewSender builds a Sender with one HTTP client per recipient: no proxy, no redirects, the
// recipient's timeout, and a dialer that checks the address of every connection.
func NewSender(cfg SenderConfig) *Sender {
	s := &Sender{clients: make(map[string]*recipientClient, len(cfg.Recipients))}
	lookup := cfg.LookupHost
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	for _, r := range cfg.Recipients {
		private := r.AllowPrivate && cfg.AllowPrivate
		dialer := &net.Dialer{
			Timeout: r.Timeout,
			// Control sees the address of the socket about to connect, after name resolution, so a
			// name that resolves to a forbidden address (DNS rebinding included) is refused here.
			Control: func(_, address string, _ syscall.RawConn) error {
				if private {
					return nil
				}
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return errBlocked
				}
				addr, err := netip.ParseAddr(host)
				if err != nil || webhookaddr.Forbidden(addr) {
					return errBlocked
				}
				return nil
			},
		}
		transport := &http.Transport{
			Proxy:                  nil, // HTTP(S)_PROXY are ignored
			DialContext:            dialFunc(dialer, lookup),
			TLSClientConfig:        cfg.TLSConfig,
			TLSHandshakeTimeout:    min(r.Timeout, maxHandshake),
			MaxResponseHeaderBytes: MaxResponseHeaderBytes,
			ForceAttemptHTTP2:      true,
			DisableCompression:     true,
		}
		s.clients[r.ID] = &recipientClient{rec: r, client: &http.Client{
			Transport:     transport,
			Timeout:       r.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}}
	}
	return s
}

// dialFunc resolves the host itself and connects to each address through dialer, whose Control
// checks the address. A literal IP goes straight to the dialer.
func dialFunc(dialer *net.Dialer, lookup func(context.Context, string) ([]netip.Addr, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		if _, err := netip.ParseAddr(host); err == nil {
			return dialer.DialContext(ctx, network, address)
		}
		addrs, err := lookup(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(addrs) == 0 {
			return nil, &net.DNSError{Err: "no addresses", Name: host, IsNotFound: true}
		}
		var last error
		for _, a := range addrs {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(a.String(), port))
			if err == nil {
				return conn, nil
			}
			last = err
			if ctx.Err() != nil {
				break
			}
		}
		return nil, last
	}
}

// envelope is the body of 04 section 6. Struct fields are serialized in declaration order and the
// keys of Data are sorted by encoding/json, so the bytes are the same on every attempt.
type envelope struct {
	EventID    string         `json:"event_id"`
	EventType  string         `json:"event_type"`
	OccurredAt string         `json:"occurred_at"`
	TicketID   string         `json:"ticket_id"`
	Data       map[string]any `json:"data"`
}

// Body returns the deterministic serialization of an event.
func Body(e port.Event) ([]byte, error) {
	data := e.Data
	if data == nil {
		data = map[string]any{}
	}
	return json.Marshal(envelope{
		EventID: e.ID.String(), EventType: e.Type, OccurredAt: e.OccurredAt.UTC().Format(time.RFC3339Nano),
		TicketID: e.TicketID.String(), Data: data,
	})
}

// Sign returns the value of X-TT-Signature: "v1=" and the hex HMAC-SHA256 of timestamp + "." + body.
func Sign(secret []byte, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return SignatureVersion + "=" + hex.EncodeToString(mac.Sum(nil))
}

// Send makes one request. The result carries the HTTP status and an error code, never the answer
// body, the URL or the secret. A body above the recipient's limit is not sent.
func (s *Sender) Send(ctx context.Context, r port.WebhookRequest) port.WebhookResult {
	c, ok := s.clients[r.RecipientID]
	if !ok {
		return port.WebhookResult{ErrorCode: port.WebhookErrUnknownRecipient}
	}
	body, err := Body(r.Event)
	if err != nil {
		return port.WebhookResult{ErrorCode: port.WebhookErrPayloadTooLarge}
	}
	if len(body) > c.rec.MaxBodyBytes {
		return port.WebhookResult{ErrorCode: port.WebhookErrPayloadTooLarge}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.rec.URL, bytes.NewReader(body))
	if err != nil {
		return port.WebhookResult{ErrorCode: port.WebhookErrNetwork}
	}
	ts := strconv.FormatInt(r.Timestamp.Unix(), 10)
	eventID := r.Event.ID.String()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-TT-Event-Id", eventID)
	req.Header.Set("Idempotency-Key", eventID)
	req.Header.Set("X-TT-Delivery-Id", r.DeliveryID.String())
	req.Header.Set("X-TT-Event-Type", r.Event.Type)
	req.Header.Set("X-TT-Timestamp", ts)
	req.Header.Set("X-TT-Signature", Sign(c.rec.Secret, ts, body))
	req.Header.Set("User-Agent", UserAgent)

	resp, err := c.client.Do(req)
	if err != nil {
		return port.WebhookResult{ErrorCode: classify(err)}
	}
	defer func() { _ = resp.Body.Close() }()
	// Read at most 64 KiB and drop it: an endless body cannot hang or fill the process.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxResponseBytes))
	return port.WebhookResult{HTTPStatus: resp.StatusCode}
}

// classify maps a transport error to a code. The error text is not used: it may contain the URL.
func classify(err error) string {
	var (
		certVerify *tls.CertificateVerificationError
		unknownCA  x509.UnknownAuthorityError
		hostname   x509.HostnameError
		invalid    x509.CertificateInvalidError
		recordHdr  tls.RecordHeaderError
		alert      tls.AlertError
		netErr     net.Error
	)
	switch {
	case errors.Is(err, errBlocked):
		return port.WebhookErrBlockedAddress
	case errors.As(err, &certVerify), errors.As(err, &unknownCA), errors.As(err, &hostname),
		errors.As(err, &invalid), errors.As(err, &recordHdr), errors.As(err, &alert):
		return port.WebhookErrTLS
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return port.WebhookErrTimeout
	}
	return port.WebhookErrNetwork
}
