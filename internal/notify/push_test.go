package notify

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"

	"crypto/ecdsa"
	"crypto/elliptic"
	"math/big"
)

func TestABrowserOpensThePushAndItsSignatureChecks(t *testing.T) {
	out := newOutside(t)
	phone := newBrowser(t, 1, "https://web.push.apple.com/abc")
	key := testKey(t)
	p := NewPusher(key, "mailto:ops@example.com", out)

	got := p.To(t.Context(), []Device{phone.Device}, payload(alert(WayPush)))

	if len(got) != 1 || !got[0].OK || got[0].Status != http.StatusCreated {
		t.Fatalf("outcomes %+v", got)
	}
	sent := out.pushes[0]
	if sent.url != phone.Endpoint {
		t.Errorf("posted to %s", sent.url)
	}
	for header, want := range map[string]string{"TTL": "43200", "Urgency": "high", "Content-Encoding": "aes128gcm"} {
		if has := sent.header.Get(header); has != want {
			t.Errorf("%s is %q, not %q", header, has, want)
		}
	}
	shown := phone.open(t, sent.body)
	want := map[string]string{"title": "Wembanyama is out", "body": "Start Chet Holmgren at C", "url": "/week", "tag": "lineup:7"}
	for field, text := range want {
		if shown[field] != text {
			t.Errorf("%s is %q, not %q", field, shown[field], text)
		}
	}

	// vapid t=<jwt>, k=<the public half>
	token, public, ok := strings.Cut(strings.TrimPrefix(sent.header.Get("Authorization"), "vapid t="), ", k=")
	if !ok || public != key.public {
		t.Fatalf("authorization %q", sent.header.Get("Authorization"))
	}
	point, _ := base64.RawURLEncoding.DecodeString(public)
	signer := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(point[1:33]), Y: new(big.Int).SetBytes(point[33:])}
	claims := jwt.MapClaims{}
	if _, err := jwt.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) { return signer, nil },
		jwt.WithAudience("https://web.push.apple.com"), jwt.WithExpirationRequired()); err != nil {
		t.Fatal(err)
	}
	if claims["sub"] != "mailto:ops@example.com" {
		t.Errorf("sub is %v", claims["sub"])
	}
	// Apple refuses a token that lasts over a day
	if exp, _ := claims.GetExpirationTime(); time.Until(exp.Time) > 24*time.Hour {
		t.Errorf("the token lasts until %v", exp)
	}
}

func TestWhatBecameOfAPush(t *testing.T) {
	phone := newBrowser(t, 1, "https://web.push.apple.com/abc")
	for status, want := range map[int]Outcome{
		200: {OK: true, Status: 200},
		404: {Gone: true, Status: 404},
		410: {Gone: true, Status: 410},
		403: {Status: 403, Why: `HTTP 403 {"reason":"said by the push service"}`},
		500: {Status: 500, Why: `HTTP 500 {"reason":"said by the push service"}`},
		// Not followed: the address it names is nobody's push service
		307: {Status: 307, Why: `HTTP 307 {"reason":"said by the push service"}`},
	} {
		out := newOutside(t)
		out.push = status
		got := NewPusher(testKey(t), "https://www.courtvision.dev", out).To(t.Context(), []Device{phone.Device}, payload(alert(WayPush)))
		if got[0] != want {
			t.Errorf("%d: %+v, not %+v", status, got[0], want)
		}
		if len(out.pushes) != 1 {
			t.Errorf("%d: posted %d times", status, len(out.pushes))
		}
	}
}

func TestAPushThatCantBeMadeIsAnOutcome(t *testing.T) {
	out := newOutside(t)
	p := NewPusher(testKey(t), "https://www.courtvision.dev", out)
	good := newBrowser(t, 1, "https://web.push.apple.com/abc").Device
	badKeys, elsewhere := good, good
	badKeys.P256dh = "nonsense"
	elsewhere.Endpoint = "https://10.0.0.5/internal"

	got := p.To(t.Context(), []Device{badKeys, elsewhere}, payload(alert(WayPush)))
	if got[0].OK || got[0].Gone || got[0].Why == "" {
		t.Errorf("unreadable keys: %+v", got[0])
	}
	if got[1].OK || !got[1].Gone {
		t.Errorf("an address of its own choosing: %+v", got[1])
	}
	if len(out.pushes) != 0 {
		t.Errorf("posted to %s", out.pushes[0].url)
	}

	out.down = true
	got = p.To(t.Context(), []Device{good}, payload(alert(WayPush)))
	if got[0].OK || got[0].Gone || got[0].Why != "connection refused" {
		t.Errorf("no answer, and the reason must not hold the endpoint: %+v", got[0])
	}
}

func TestOnlyThePushServicesAreEndpoints(t *testing.T) {
	for _, endpoint := range []string{
		"https://web.push.apple.com/QGuQyavXutnMH8iP1TkDS",
		"https://fcm.googleapis.com/fcm/send/dEbLs6Ya:APA91b",
		"https://updates.push.services.mozilla.com/wpush/v2/gAAAAA",
		"https://wns2-par02p.notify.windows.com/w/?token=BQYAAA",
		"https://web.push.apple.com:443/x",
		"https://WEB.PUSH.APPLE.COM./x",
	} {
		if !isPushEndpoint(endpoint) {
			t.Errorf("%s was refused", endpoint)
		}
	}
	for _, endpoint := range []string{
		"http://web.push.apple.com/x",
		"https://web.push.apple.com:8443/x",
		"https://push.apple.com.evil.example/x",
		"https://evilpush.apple.com/x",
		"https://user:pw@fcm.googleapis.com/x",
		"https://localhost/x",
		"https://169.254.169.254/latest",
		"not a url", "",
	} {
		if isPushEndpoint(endpoint) {
			t.Errorf("%s was taken", endpoint)
		}
	}
}

func TestATapOpensOnlyOurPages(t *testing.T) {
	for _, url := range []string{
		"/", "/home", "/account?v=automation", "/week#today",
		"https://data.courtvision.dev/quality?run=5", "https://www.courtvision.dev/week", "https://courtvision.dev",
	} {
		if got := link(url); got != url {
			t.Errorf("%q opens %q", url, got)
		}
	}
	for _, url := range []string{
		"//evil.example/x", `/\evil.example/x`, `/\/evil.example/x`, `/home\..\x`,
		"/\t/evil.example/x", "/\n/evil.example", "/home x", "/home\x7f", "", "home",
		"https://example.com/x", "https://courtvision.dev.evil.example", "https://evilcourtvision.dev",
		"https://courtvision.dev@evil.example", "https://me:pw@data.courtvision.dev", "http://data.courtvision.dev",
		`https://evil.example\.courtvision.dev`, "https://data.courtvision.dev:8443", "javascript:alert(1)",
	} {
		if got := link(url); got != "/" {
			t.Errorf("%q opens %q", url, got)
		}
	}
}

func TestWhatAPushShows(t *testing.T) {
	phone := newBrowser(t, 1, "https://web.push.apple.com/abc")
	shown := func(n Notification) map[string]string {
		out := newOutside(t)
		if got := NewPusher(testKey(t), "https://www.courtvision.dev", out).To(t.Context(), []Device{phone.Device}, payload(n)); !got[0].OK {
			t.Fatalf("%+v", got[0])
		}
		return phone.open(t, out.pushes[0].body)
	}

	long := shown(Notification{Key: "k", Title: strings.Repeat("é", 200), Line: strings.Repeat("wörd ", 100), Body: "b"})
	if n := utf8.RuneCountInString(long["title"]); n != maxTitle || !strings.HasSuffix(long["title"], "…") {
		t.Errorf("a title of %d: %s", n, long["title"])
	}
	if n := utf8.RuneCountInString(long["body"]); n > maxLine || !strings.HasSuffix(long["body"], "wörd…") {
		t.Errorf("a line of %d: %s", n, long["body"])
	}

	plain := shown(Notification{Key: "k", Title: "<b>A & B</b>", Body: "\n  \n The first line.\nThe second."})
	if plain["title"] != "<b>A & B</b>" || plain["body"] != "The first line." || plain["url"] != "/" || plain["tag"] != "k" {
		t.Errorf("with only what is needed: %v", plain)
	}

	// A payload over the push services' limit would reach no phone
	most := Notification{Key: strings.Repeat("🏀", 2000), Title: strings.Repeat("🏀", 2000), Body: strings.Repeat("🏀", 9000), URL: "/" + strings.Repeat("a", maxURL-1)}
	full := shown(most)
	if full["url"] != most.URL || len(full["tag"]) != maxTag || shown(most)["tag"] != full["tag"] {
		t.Errorf("at its longest: %v", full)
	}
	for _, odd := range []string{"\x00", `"`, "\\", "\u2028", "\x7f", "🏀"} {
		// 4,096 bytes less what the encryption adds
		if n := payload(Notification{Key: strings.Repeat(odd, 64/len(odd)), Title: strings.Repeat(odd, 500), Line: strings.Repeat(odd, 500),
			URL: "/" + strings.Repeat(odd, 999/len(odd))}); len(n) > 3900 {
			t.Errorf("%q makes a payload of %d bytes", odd, len(n))
		}
	}
	most.URL, most.Tag = most.URL+"a", strings.Repeat("t", 5000)
	if over := shown(most); over["url"] != "/" || len(over["tag"]) != maxTag || over["tag"] == full["tag"] {
		t.Errorf("past it: %v", over)
	}
}

func TestParseVAPIDKey(t *testing.T) {
	// A pair from cv_core.web_push.generate_vapid_keys, made for this test
	const private, public = "TyjgrLS8srVp4Cqs_8-IhvTfSFqcHzNu1ZCFd2Zwpgw", "BC2DcMn8UI27korHSDYAC1NQY8Za8f6r9BfV-XlMmXKdYwod8vhsPDXZtvrvpaxNsW0z7aKysuCDWw-UC0pg8Ag"
	for _, text := range []string{private, private + "="} {
		key, err := ParseVAPIDKey(text)
		if err != nil || key.public != public || key.private != private {
			t.Errorf("%q: %+v, %v", text, key, err)
		}
	}
	for _, text := range []string{"", "not a key", "c2hvcnQ", strings.Repeat("A", 43)} {
		if _, err := ParseVAPIDKey(text); err == nil || (text != "" && strings.Contains(err.Error(), text)) {
			t.Errorf("%q: %v", text, err)
		}
	}
}
