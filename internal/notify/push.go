package notify

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	webpush "github.com/SherClockHolmes/webpush-go"
)

const (
	// What a push shows of a text, in characters. The payload a push service carries is
	// capped near 4 KB, and a notification needs far less.
	maxTitle = 120
	maxLine  = 240
	// The two that can't be cut, in bytes: a longer tag goes as its hash, and a longer
	// address as the app's start.
	maxTag = 64
	maxURL = 1000
	// pushTTL is how long a push service keeps a push for a device that is offline. An
	// alert is about today, so one never arrives the next morning.
	pushTTL = 12 * time.Hour
	// sendTimeout bounds one request, to a push service or to Resend.
	sendTimeout = 10 * time.Second
)

// pushHosts are the browser vendors' push services. A subscription's endpoint is an
// address that a browser hands over and this service posts to, so only these are
// taken: anything else would let a client point it at an address of its choosing.
// Google's serves Chrome, Android, Samsung Internet and Opera; Apple's Safari on
// iPhone, iPad and Mac; Mozilla's Firefox; Microsoft's Edge.
var pushHosts = []string{"fcm.googleapis.com", "push.apple.com", "push.services.mozilla.com", "notify.windows.com"}

// appHost is ours, with every subdomain of it.
const appHost = "courtvision.dev"

// VAPIDKey is the pair that signs a push. Only the private half is a setting, so the
// two can't drift apart.
type VAPIDKey struct{ private, public string }

// ParseVAPIDKey reads the private half: a P-256 scalar of 32 bytes in base64url, as
// cv_core.web_push.generate_vapid_keys prints it.
func ParseVAPIDKey(text string) (VAPIDKey, error) {
	if text == "" {
		return VAPIDKey{}, errors.New("VAPID_PRIVATE_KEY is required")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(text, "="))
	if err != nil {
		return VAPIDKey{}, errors.New("VAPID_PRIVATE_KEY is not base64url")
	}
	key, err := ecdh.P256().NewPrivateKey(raw)
	if err != nil {
		return VAPIDKey{}, errors.New("VAPID_PRIVATE_KEY is not a P-256 key of 32 bytes")
	}
	return VAPIDKey{
		private: base64.RawURLEncoding.EncodeToString(raw),
		public:  base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
	}, nil
}

// Device is a browser that turned push on (a row of usr.push_subscriptions).
type Device struct {
	ID       int
	Endpoint string
	P256dh   string
	Auth     string
}

// Outcome is what became of one push. Gone: the device is to be dropped. Why is for
// its row, and never for a log: a push service writes what it likes there.
type Outcome struct {
	OK     bool
	Gone   bool
	Status int // the push service's answer; 0 when there was none
	Why    string
}

// Pusher sends pushes.
type Pusher struct {
	key     VAPIDKey
	subject string
	client  *http.Client
}

// NewPusher makes a Pusher. transport is nil but in tests.
func NewPusher(key VAPIDKey, subject string, transport http.RoundTripper) *Pusher {
	return &Pusher{key: key, subject: subject, client: newClient(transport)}
}

// newClient makes a client that never follows a redirect: what is posted here goes to
// the address it was meant for, or nowhere.
func newClient(transport http.RoundTripper) *http.Client {
	return &http.Client{
		Transport:     transport,
		Timeout:       sendTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// To sends one payload to each device, all at once, and says what became of each, in
// order.
func (p *Pusher) To(ctx context.Context, devices []Device, payload []byte) []Outcome {
	outcomes := make([]Outcome, len(devices))
	var wg sync.WaitGroup
	for i, d := range devices {
		wg.Go(func() { outcomes[i] = p.push(ctx, d, payload) })
	}
	wg.Wait()
	return outcomes
}

func (p *Pusher) push(ctx context.Context, d Device, payload []byte) Outcome {
	if !isPushEndpoint(d.Endpoint) {
		// Never posted to: a stored row with such an endpoint goes like a gone one
		return Outcome{Gone: true, Why: "not a push service endpoint"}
	}
	// A copy, because the library writes its padding into the slice it is handed
	res, err := webpush.SendNotificationWithContext(ctx, bytes.Clone(payload),
		&webpush.Subscription{Endpoint: d.Endpoint, Keys: webpush.Keys{P256dh: d.P256dh, Auth: d.Auth}},
		&webpush.Options{
			HTTPClient: p.client,
			// The library puts mailto: in front of whatever isn't https itself
			Subscriber:      strings.TrimPrefix(p.subject, "mailto:"),
			TTL:             int(pushTTL.Seconds()),
			Urgency:         webpush.UrgencyHigh,
			VAPIDPublicKey:  p.key.public,
			VAPIDPrivateKey: p.key.private,
		})
	if err != nil {
		return Outcome{Why: cut(cause(err).Error(), 300)}
	}
	defer res.Body.Close()
	said, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
	switch {
	case res.StatusCode >= 200 && res.StatusCode < 300:
		return Outcome{OK: true, Status: res.StatusCode}
	case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusGone:
		return Outcome{Gone: true, Status: res.StatusCode}
	default:
		return Outcome{Status: res.StatusCode, Why: cut("HTTP "+strconv.Itoa(res.StatusCode)+" "+strings.ToValidUTF8(string(said), ""), 300)}
	}
}

// cause is what went wrong with a request, without its address: a device's endpoint is
// as good as a key to it.
func cause(err error) error {
	var at *url.Error
	if errors.As(err, &at) {
		return at.Err
	}
	return err
}

func isPushEndpoint(endpoint string) bool {
	u, ok := httpsURL(endpoint)
	if !ok {
		return false
	}
	for _, host := range pushHosts {
		if under(u, host) {
			return true
		}
	}
	return false
}

// httpsURL is an https address on the default port that carries no name or password.
func httpsURL(text string) (*url.URL, bool) {
	u, err := url.Parse(text)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || (u.Port() != "" && u.Port() != "443") {
		return nil, false
	}
	return u, true
}

// under says whether an address is on host or a subdomain of it.
func under(u *url.URL, host string) bool {
	h := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	return h == host || strings.HasSuffix(h, "."+host)
}

// payload is what the app's service worker reads (public/sw.js in the frontend).
func payload(n Notification) []byte {
	line := n.Line
	if strings.TrimSpace(line) == "" {
		line = firstLine(n.Body)
	}
	tag := n.Tag
	if tag == "" {
		tag = n.Key // asked for again after a restart, it replaces itself
	}
	if len(tag) > maxTag {
		sum := sha256.Sum256([]byte(tag))
		tag = hex.EncodeToString(sum[:])
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]string{ // texts only, so there is nothing to fail
		"title": cut(strings.TrimPrefix(oneLine(n.Title), "Court Vision: "), maxTitle),
		"body":  cut(line, maxLine),
		"url":   link(n.URL),
		"tag":   tag,
	})
	return bytes.TrimSpace(out.Bytes())
}

// link is the page a tap opens: a path on the app's own site, or an https address of
// ours. Anything else is the app's start. A browser reads //host/x and /\host/x (and
// tabs or line ends inside either) as another site, so a path starts with one slash,
// and neither holds a backslash, a quote, a space or a control character.
func link(text string) string {
	odd := strings.ContainsFunc(text, func(r rune) bool { return r == '\\' || r == '"' || unicode.IsSpace(r) || unicode.IsControl(r) })
	if odd || text == "" || len(text) > maxURL {
		return "/"
	}
	if strings.HasPrefix(text, "/") && !strings.HasPrefix(text, "//") {
		return text
	}
	if u, ok := httpsURL(text); ok && under(u, appHost) {
		return text
	}
	return "/"
}

// oneLine is a text on one line, without the control characters that no screen shows
// (each of which JSON writes as six bytes).
func oneLine(text string) string {
	shown := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		return r
	}, text)
	return strings.Join(strings.Fields(shown), " ")
}

func firstLine(body string) string {
	for line := range strings.Lines(body) {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

// cut puts a text on one line of at most limit characters, the last an ellipsis when
// some of it had to go.
func cut(text string, limit int) string {
	runes := []rune(oneLine(text))
	if len(runes) <= limit {
		return string(runes)
	}
	return strings.TrimRightFunc(string(runes[:limit-1]), unicode.IsSpace) + "…"
}
