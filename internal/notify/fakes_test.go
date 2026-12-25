package notify

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
)

// The push services and Resend, played by one local server. The clients under test still
// post to the real addresses: the transport carries them here.

const (
	resendKey = "re_test"
	from      = "alerts@example.com"
	wembys    = "wemby@example.com" // user 1's address
)

type request struct {
	url    string
	header http.Header
	body   []byte
}

type outside struct {
	t      *testing.T
	server *httptest.Server

	mu     sync.Mutex
	pushes []request
	emails []request
	push   int // what a push service answers: 201 unless a test says otherwise
	mail   int // what Resend answers, 200 unless a test says otherwise
	name   string
	went   map[string]string // Resend's idempotency keys, with the text each came with
	down   bool              // nothing outside answers
}

func newOutside(t *testing.T) *outside {
	o := &outside{t: t, push: http.StatusCreated, mail: http.StatusOK, went: map[string]string{}}
	o.server = httptest.NewServer(o)
	t.Cleanup(o.server.Close)
	return o
}

func (o *outside) RoundTrip(r *http.Request) (*http.Response, error) {
	if o.down {
		return nil, errors.New("connection refused")
	}
	there := r.Clone(r.Context())
	there.Header.Set("X-Meant-For", r.URL.String())
	at, _ := url.Parse(o.server.URL)
	there.URL.Scheme, there.URL.Host = at.Scheme, at.Host
	return http.DefaultTransport.RoundTrip(there)
}

func (o *outside) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	defer o.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	got := request{r.Header.Get("X-Meant-For"), r.Header, body}
	if got.url != resendURL {
		o.pushes = append(o.pushes, got)
		if o.push >= 300 && o.push < 400 {
			w.Header().Set("Location", "https://169.254.169.254/latest")
		}
		w.WriteHeader(o.push)
		_, _ = w.Write([]byte(`{"reason":"said by the push service"}`))
		return
	}
	refuse := func(status int, name string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"statusCode": status, "name": name, "message": "about " + wembys})
	}
	if o.mail != http.StatusOK {
		refuse(o.mail, o.name)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	before, again := o.went[key]
	if again && before != string(body) {
		refuse(http.StatusConflict, "invalid_idempotent_request")
		return
	}
	o.went[key] = string(body)
	if !again {
		o.emails = append(o.emails, got)
	}
	_, _ = w.Write([]byte(`{"id":"1"}`))
}

type email struct {
	From, Subject, Text string
	To                  []string
}

func (o *outside) email(i int) email {
	o.t.Helper()
	if len(o.emails) <= i {
		o.t.Fatalf("%d emails went, not %d", len(o.emails), i+1)
	}
	var e email
	if err := json.Unmarshal(o.emails[i].body, &e); err != nil {
		o.t.Fatal(err)
	}
	return e
}

// browser is a device that can open what is pushed to it.
type browser struct {
	Device
	key  *ecdh.PrivateKey
	auth []byte
}

func newBrowser(t *testing.T, id int, endpoint string) browser {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	b64 := base64.RawURLEncoding.EncodeToString
	return browser{Device{id, endpoint, b64(key.PublicKey().Bytes()), b64(auth)}, key, auth}
}

// open reads a push as a browser does (RFC 8188 and 8291, by the standard library alone).
func (b browser) open(t *testing.T, body []byte) map[string]string {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	salt, theirs, sealed := body[:16], body[21:21+int(body[20])], body[21+int(body[20]):]
	sender, err := ecdh.P256().NewPublicKey(theirs)
	must(err)
	shared, err := b.key.ECDH(sender)
	must(err)
	info := "WebPush: info\x00" + string(b.key.PublicKey().Bytes()) + string(theirs)
	ikm, err := hkdf.Key(sha256.New, shared, b.auth, info, 32)
	must(err)
	key, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	must(err)
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	must(err)
	block, err := aes.NewCipher(key)
	must(err)
	gcm, err := cipher.NewGCM(block)
	must(err)
	plain, err := gcm.Open(nil, nonce, sealed, nil)
	must(err)
	text, _, _ := strings.Cut(string(plain), "\x02")
	var shown map[string]string
	must(json.Unmarshal([]byte(text), &shown))
	return shown
}

func testKey(t *testing.T) VAPIDKey {
	t.Helper()
	pair, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ParseVAPIDKey(base64.RawURLEncoding.EncodeToString(pair.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// table is the database, in memory.
type table struct {
	mu       sync.Mutex
	users    map[UserID]Person
	down     bool
	recorded []Outcome
}

func (tb *table) Find(_ context.Context, user UserID, team *TeamID) (Person, error) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	if tb.down {
		return Person{}, errors.New("connection refused")
	}
	who, ok := tb.users[user]
	if !ok {
		return Person{}, ErrNobody
	}
	if team == nil {
		who.TeamPicks, who.TeamsOwn = nil, ""
	}
	return who, nil
}

func (tb *table) Record(_ context.Context, _ UserID, _ []Device, outcomes []Outcome) error {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	tb.recorded = append(tb.recorded, outcomes...)
	return nil
}

// world is a sender with everything around it.
type world struct {
	*outside
	db     *table
	phone  browser
	laptop browser
	sender *Sender
	logs   *strings.Builder
}

func newWorld(t *testing.T, owners ...UserID) *world {
	w := &world{outside: newOutside(t), logs: &strings.Builder{}}
	w.phone = newBrowser(t, 1, "https://web.push.apple.com/secret-phone")
	w.laptop = newBrowser(t, 2, "https://fcm.googleapis.com/fcm/send/secret-laptop")
	w.db = &table{users: map[UserID]Person{1: {Address: wembys, Devices: []Device{w.phone.Device, w.laptop.Device}}}}
	w.restart(t, owners...)
	t.Cleanup(func() {
		for _, secret := range []string{wembys, "secret-phone", "secret-laptop"} {
			if strings.Contains(w.logs.String(), secret) {
				t.Errorf("%s is in the log:\n%s", secret, w.logs)
			}
		}
	})
	return w
}

// restart is a new process on the same database.
func (w *world) restart(t *testing.T, owners ...UserID) {
	w.sender = NewSender(w.db, NewPusher(testKey(t), "https://www.courtvision.dev", w.outside),
		NewMailer(resendKey, from, w.outside), owners, zerolog.New(zerolog.SyncWriter(w.logs)))
	w.sender.KnowOwners(t.Context())
}

func (w *world) send(n Notification) (Sent, error) {
	return w.sender.Send(w.t.Context(), n)
}

func (w *world) set(change func(*Person)) {
	who := w.db.users[1]
	change(&who)
	w.db.users[1] = who
}

func alert(by Way) Notification {
	return Notification{Key: "late:1", UserID: 1, By: by, Title: "Court Vision: Wembanyama is out",
		Line: "Start Chet Holmgren at C", Body: "Team: Goblins\n\nVictor Wembanyama is out.", URL: "/week", Tag: "lineup:7"}
}

func ofKind(kind Kind) Notification {
	n, team := alert(WayPick), TeamID(7)
	n.Kind, n.TeamID = &kind, &team
	return n
}
