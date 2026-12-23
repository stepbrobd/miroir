package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ysun.co/miroir/config"
)

const (
	tgHandle   = "alice.test"
	tgOwner    = "did:plc:alice"
	tgRepoDID  = "did:plc:repo"
	tgPassword = "app-password"
)

// tgFake plays the pds, the plc directory, the appview, pocket and the knot
// on one tls server, and hands every tangled call to handle
type tgFake struct {
	t      *testing.T
	srv    *httptest.Server
	handle http.HandlerFunc

	mu          sync.Mutex
	calls       []string          // xrpc methods in order, logins and token mints left out
	auds        map[string]string // aud of the last token minted per lxm
	auth        map[string]string // authorization header of the last call per method
	bodies      map[string][]byte // request body of the last call per method
	used        map[string]bool
	minted      int
	sessions    int
	loginStatus int // fails createSession with this status when non zero
}

func newTgFake(t *testing.T, handle http.HandlerFunc) *tgFake {
	t.Helper()
	f := &tgFake{
		t:      t,
		handle: handle,
		auds:   map[string]string{},
		auth:   map[string]string{},
		bodies: map[string][]byte{},
		used:   map[string]bool{},
	}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// host is the knot's host, and every other service shares it
func (f *tgFake) host() string { return strings.TrimPrefix(f.srv.URL, "https://") }

func (f *tgFake) forge() *tgForge {
	hc := f.srv.Client()
	return &tgForge{
		hc: hc,
		res: resolver{
			hc:        hc,
			plc:       f.srv.URL + "/plc",
			lookupTXT: noTXT,
			handleURL: func(string) string { return f.srv.URL + "/.well-known/atproto-did" },
			webURL:    func(string) string { return f.srv.URL + "/.well-known/did.json" },
		},
		password:   tgPassword,
		appview:    f.srv.URL,
		appviewDID: "did:web:appview.test",
		pocket:     f.srv.URL,
		pocketDID:  "did:web:pocket.test#tangled_pocket",
		knot:       f.host(),
		now:        func() time.Time { return time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC) },
	}
}

func noTXT(context.Context, string) ([]string, error) {
	return nil, &net.DNSError{Err: "no such host", IsNotFound: true}
}

func (f *tgFake) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/atproto-did":
		fmt.Fprint(w, tgOwner)
		return
	case "/missing":
		w.WriteHeader(http.StatusNotFound)
		return
	case "/plc/" + tgOwner:
		writeJSON(w, map[string]any{
			"id":          tgOwner,
			"alsoKnownAs": []string{"at://" + tgHandle},
			"service": []map[string]string{{
				"id":              "#atproto_pds",
				"type":            "AtprotoPersonalDataServer",
				"serviceEndpoint": f.srv.URL,
			}},
		})
		return
	case "/plc/" + tgRepoDID:
		writeJSON(w, map[string]any{
			"id": tgRepoDID,
			"service": []map[string]string{{
				"id":              "#tangled_knot",
				"type":            "TangledKnot",
				"serviceEndpoint": f.srv.URL,
			}},
		})
		return
	}
	nsid, ok := strings.CutPrefix(r.URL.Path, "/xrpc/")
	if !ok {
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("read body: %v", err)
	}
	authz := r.Header.Get("Authorization")

	f.mu.Lock()
	switch nsid {
	case "com.atproto.server.createSession":
		f.sessions++
		status := f.loginStatus
		f.mu.Unlock()
		var in map[string]string
		if err := json.Unmarshal(body, &in); err != nil || in["identifier"] != tgOwner || in["password"] != tgPassword {
			f.t.Errorf("createSession body %s", body)
		}
		if status != 0 {
			w.WriteHeader(status)
			fmt.Fprint(w, `{"error":"AuthenticationRequired","message":"Invalid identifier or password"}`)
			return
		}
		writeJSON(w, map[string]string{"accessJwt": "access", "refreshJwt": "refresh", "did": tgOwner, "handle": tgHandle})
		return
	case "com.atproto.server.getServiceAuth":
		if authz != "Bearer access" {
			f.t.Errorf("getServiceAuth authorization %q", authz)
		}
		aud, lxm := r.URL.Query().Get("aud"), r.URL.Query().Get("lxm")
		f.minted++
		f.auds[lxm] = aud
		token := fmt.Sprintf("svc|%d|%s|%s", f.minted, aud, lxm)
		f.mu.Unlock()
		writeJSON(w, map[string]string{"token": token})
		return
	}
	f.calls = append(f.calls, nsid)
	f.auth[nsid] = authz
	f.bodies[nsid] = body
	// a service token is single use and bound to the method it was minted for
	if tok, ok := strings.CutPrefix(authz, "Bearer svc|"); ok {
		if parts := strings.SplitN(tok, "|", 3); len(parts) != 3 || parts[2] != nsid {
			f.t.Errorf("%s called with a token minted for %q", nsid, tok)
		}
		if f.used[tok] {
			f.t.Errorf("%s reused token %q", nsid, tok)
		}
		f.used[tok] = true
	}
	f.mu.Unlock()
	r.Body = io.NopCloser(bytes.NewReader(body))
	f.handle(w, r)
}

func (f *tgFake) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *tgFake) aud(lxm string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.auds[lxm]
}

func (f *tgFake) authOf(nsid string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.auth[nsid]
}

func (f *tgFake) sessionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions
}

func (f *tgFake) body(t *testing.T, nsid string) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var out map[string]any
	if err := json.Unmarshal(f.bodies[nsid], &out); err != nil {
		t.Fatalf("%s body %q: %v", nsid, f.bodies[nsid], err)
	}
	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func tgNotFound(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNotFound)
	fmt.Fprint(w, `{"error":"RecordNotFound","message":"record not found"}`)
}

// tgPocketEmpty answers a pocket read for a name nobody holds, pocket names
// the error NotFound and its status is not relied on
func tgPocketEmpty(w http.ResponseWriter) {
	w.WriteHeader(http.StatusBadRequest)
	fmt.Fprint(w, `{"error":"NotFound","message":"no such record"}`)
}

// tgPocketHeld answers a pocket read with the declaration of tgRepoDID
func tgPocketHeld(w http.ResponseWriter) {
	writeJSON(w, map[string]any{"value": map[string]string{
		"$type":     "org.tangled.repo.declaration",
		"repo":      tgRepoDID,
		"createdAt": "2026-01-01T00:00:00.000Z",
	}})
}

// tgKnotManifest answers a knot getRecord with manifest
func tgKnotManifest(w http.ResponseWriter, manifest map[string]any) {
	writeJSON(w, map[string]any{
		"uri":   "at://" + tgRepoDID + "/org.tangled.repo.manifest/self",
		"cid":   "bafyknot",
		"value": manifest,
	})
}

// tgFound answers getRepoByName with a manifest on the fake's knot
func (f *tgFake) tgFound(w http.ResponseWriter, manifest map[string]any) {
	writeJSON(w, map[string]any{
		"uri":   "at://" + tgRepoDID + "/org.tangled.repo.manifest/self",
		"cid":   "bafyappview",
		"knot":  f.host(),
		"value": manifest,
	})
}

func tgManifestOf(desc, visibility string) map[string]any {
	m := map[string]any{
		"$type":              "org.tangled.repo.manifest",
		"createdAt":          "2026-01-01T00:00:00.000Z",
		"declaration":        map[string]string{"name": "x", "owner": tgOwner},
		"contributionPolicy": "anyone",
		"spindle":            "did:web:spindle.test",
		"x-tngl-editor":      tgOwner,
	}
	if desc != "" {
		m["description"] = desc
	}
	if visibility != "" {
		m["visibility"] = visibility
	}
	return m
}

func TestResolverHandleOverDNS(t *testing.T) {
	f := newTgFake(t, nil)
	r := f.forge().res
	r.lookupTXT = func(_ context.Context, name string) ([]string, error) {
		if name != "_atproto."+tgHandle {
			t.Errorf("lookup %q", name)
		}
		return []string{"unrelated", "did=" + tgOwner}, nil
	}
	r.handleURL = func(string) string {
		t.Error("https resolution used although dns answered")
		return f.srv.URL + "/.well-known/atproto-did"
	}
	got, err := r.resolve(t.Context(), "Alice.Test")
	if err != nil {
		t.Fatal(err)
	}
	if got.did != tgOwner || got.pds != f.srv.URL {
		t.Fatalf("got %+v", got)
	}
}

func TestResolverHandleOverHTTPS(t *testing.T) {
	f := newTgFake(t, nil)
	got, err := f.forge().res.resolve(t.Context(), tgHandle)
	if err != nil {
		t.Fatal(err)
	}
	if got.did != tgOwner || got.pds != f.srv.URL {
		t.Fatalf("got %+v", got)
	}
}

func TestResolverRejectsUnclaimedHandle(t *testing.T) {
	f := newTgFake(t, nil)
	if _, err := f.forge().res.resolve(t.Context(), "mallory.test"); err == nil {
		t.Fatal("expected an error for a handle the document does not claim")
	}
}

func TestResolverRejectsConflictingDNSRecords(t *testing.T) {
	f := newTgFake(t, nil)
	r := f.forge().res
	r.lookupTXT = func(context.Context, string) ([]string, error) {
		return []string{"did=" + tgOwner, "did=did:plc:other"}, nil
	}
	r.handleURL = func(string) string { return f.srv.URL + "/missing" }
	if _, err := r.resolve(t.Context(), tgHandle); err == nil {
		t.Fatal("expected an error for conflicting dns records")
	}
}

func TestResolverRejectsPlainHTTPPDS(t *testing.T) {
	doc := didDocument{ID: tgOwner}
	doc.Service = append(doc.Service, didService{ID: "#atproto_pds", Type: "AtprotoPersonalDataServer", ServiceEndpoint: "http://pds.test"})
	if _, err := doc.pds(); err == nil {
		t.Fatal("expected an error for a pds served over plain http")
	}
}

// following a redirect would resend the login body, and on the same host the
// token too, to wherever it points, plain http included
func TestXrpcDoesNotFollowRedirects(t *testing.T) {
	var hits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer plain.Close()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	in := map[string]string{"identifier": tgOwner, "password": tgPassword}
	err := xrpc(t.Context(), srv.Client(), srv.URL, "com.atproto.server.createSession", "token", nil, in, nil)
	if !xrpcIs(err, http.StatusTemporaryRedirect, "") {
		t.Fatalf("expected the redirect as an error, got %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("redirect followed %d times", n)
	}
}

func TestXrpcCapsResponseBody(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"token":"%s"}`, strings.Repeat("a", 2<<20))
	}))
	defer srv.Close()
	var out struct {
		Token string `json:"token"`
	}
	if err := xrpc(t.Context(), srv.Client(), srv.URL, "com.example.big", "", nil, nil, &out); err == nil {
		t.Fatal("expected an error for a body over the limit")
	}
}

func TestTangledSyncLogsInOnce(t *testing.T) {
	f := newTgFake(t, nil)
	f.handle = func(w http.ResponseWriter, r *http.Request) { f.tgFound(w, tgManifestOf("d", "private")) }
	g := f.forge()
	desc := "d"
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := g.Sync(t.Context(), tgHandle, Meta{Name: "x", Desc: &desc, Vis: config.Private}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := f.sessionCount(); n != 1 {
		t.Fatalf("createSession called %d times, want 1", n)
	}
}

func TestTangledSyncKeepsRefusedLogin(t *testing.T) {
	f := newTgFake(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected %s after a refused login", r.URL.Path)
	})
	f.loginStatus = http.StatusUnauthorized
	g := f.forge()
	for range 3 {
		err := g.Sync(t.Context(), tgHandle, Meta{Name: "x"})
		if err == nil {
			t.Fatal("expected a login error")
		}
		if strings.Contains(err.Error(), tgPassword) {
			t.Fatalf("error leaks the password: %v", err)
		}
	}
	if n := f.sessionCount(); n != 1 {
		t.Fatalf("createSession called %d times, want 1", n)
	}
}

func TestTangledSyncCreatesPublicRepo(t *testing.T) {
	f := newTgFake(t, nil)
	f.handle = func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/xrpc/") {
		case "org.tangled.repo.getRepoByName":
			if q := r.URL.Query(); q.Get("owner") != tgOwner || q.Get("name") != "X" {
				t.Errorf("getRepoByName query %v", q)
			}
			tgNotFound(w)
		case "com.bad-example.pocket.getRecord":
			if q := r.URL.Query(); q.Get("collection") != "org.tangled.repo.declaration" || q.Get("rkey") != "x" {
				t.Errorf("pocket getRecord query %v", q)
			}
			tgPocketEmpty(w)
		case "org.tangled.repo.createRepo":
			writeJSON(w, map[string]string{"did": tgRepoDID, "key": "zkey"})
		case "com.atproto.repo.createRecord":
			writeJSON(w, map[string]string{"uri": "at://" + tgOwner + "/org.tangled.repo.declaration/x", "cid": "bafydecl"})
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
	desc := "hello"
	if err := f.forge().Sync(t.Context(), tgHandle, Meta{Name: "X", Desc: &desc, Vis: config.Public}); err != nil {
		t.Fatal(err)
	}
	want := []string{"org.tangled.repo.getRepoByName", "com.bad-example.pocket.getRecord", "org.tangled.repo.createRepo", "com.atproto.repo.createRecord"}
	if got := f.log(); !slices.Equal(got, want) {
		t.Fatalf("calls: got %v want %v", got, want)
	}
	if got := f.aud("org.tangled.repo.getRepoByName"); got != "did:web:appview.test" {
		t.Errorf("getRepoByName aud %q", got)
	}
	if got := f.aud("com.bad-example.pocket.getRecord"); got != "did:web:pocket.test#tangled_pocket" {
		t.Errorf("pocket getRecord aud %q", got)
	}
	knotDID := "did:web:" + strings.ReplaceAll(f.host(), ":", "%3A")
	if got := f.aud("org.tangled.repo.createRepo"); got != knotDID {
		t.Errorf("createRepo aud %q want %q", got, knotDID)
	}
	create := f.body(t, "org.tangled.repo.createRepo")
	if create["name"] != "X" || create["description"] != "hello" || create["createdAt"] != "2026-12-23T12:00:00.000Z" {
		t.Errorf("createRepo body %v", create)
	}
	if _, ok := create["private"]; ok {
		t.Errorf("public createRepo carries private: %v", create)
	}
	if got := f.authOf("com.atproto.repo.createRecord"); got != "Bearer access" {
		t.Errorf("createRecord authorization %q", got)
	}
	decl := f.body(t, "com.atproto.repo.createRecord")
	record, _ := decl["record"].(map[string]any)
	if decl["repo"] != tgOwner || decl["collection"] != "org.tangled.repo.declaration" || decl["rkey"] != "x" ||
		record["$type"] != "org.tangled.repo.declaration" || record["repo"] != tgRepoDID || record["createdAt"] != "2026-12-23T12:00:00.000Z" {
		t.Errorf("createRecord body %v", decl)
	}
}

func TestTangledSyncCreatesPrivateRepo(t *testing.T) {
	f := newTgFake(t, nil)
	f.handle = func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/xrpc/") {
		case "org.tangled.repo.getRepoByName":
			tgNotFound(w)
		case "com.bad-example.pocket.getRecord":
			tgPocketEmpty(w)
		case "org.tangled.repo.createRepo":
			writeJSON(w, map[string]string{"did": tgRepoDID})
		case "com.bad-example.pocket.putRecord":
			writeJSON(w, map[string]string{})
		case "org.tangled.space.refreshLease":
			writeJSON(w, map[string]any{"leases": []any{}})
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
	if err := f.forge().Sync(t.Context(), tgHandle, Meta{Name: "x", Vis: config.Private}); err != nil {
		t.Fatal(err)
	}
	want := []string{"org.tangled.repo.getRepoByName", "com.bad-example.pocket.getRecord", "org.tangled.repo.createRepo", "com.bad-example.pocket.putRecord", "org.tangled.space.refreshLease"}
	if got := f.log(); !slices.Equal(got, want) {
		t.Fatalf("calls: got %v want %v", got, want)
	}
	create := f.body(t, "org.tangled.repo.createRepo")
	if create["private"] != true {
		t.Errorf("createRepo body %v", create)
	}
	if _, ok := create["description"]; ok {
		t.Errorf("empty description sent: %v", create)
	}
	if got := f.aud("com.bad-example.pocket.putRecord"); got != "did:web:pocket.test#tangled_pocket" {
		t.Errorf("pocket aud %q", got)
	}
	put := f.body(t, "com.bad-example.pocket.putRecord")
	record, _ := put["record"].(map[string]any)
	if put["collection"] != "org.tangled.repo.declaration" || put["rkey"] != "x" || record["repo"] != tgRepoDID {
		t.Errorf("pocket body %v", put)
	}
	if lease := f.body(t, "org.tangled.space.refreshLease"); lease["repo"] != tgRepoDID {
		t.Errorf("refreshLease body %v", lease)
	}
	// the web app mints the lease token for the repo, as for every knot procedure on one repo
	if got := f.aud("org.tangled.space.refreshLease"); got != tgRepoDID {
		t.Errorf("refreshLease aud %q", got)
	}
}

func TestTangledSyncUndoesPrivateCreateWhenDeclarationFails(t *testing.T) {
	f := newTgFake(t, nil)
	f.handle = func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/xrpc/") {
		case "org.tangled.repo.getRepoByName":
			tgNotFound(w)
		case "com.bad-example.pocket.getRecord":
			tgPocketEmpty(w)
		case "org.tangled.repo.createRepo":
			writeJSON(w, map[string]string{"did": tgRepoDID})
		case "com.bad-example.pocket.putRecord":
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprint(w, `{"error":"UpstreamFailure","message":"pocket is down"}`)
		case "com.bad-example.pocket.deleteRecord":
			// the write never landed, pocket names the miss and picks its own status
			tgPocketEmpty(w)
		case "org.tangled.repo.deleteRepo":
			writeJSON(w, map[string]string{})
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
	err := f.forge().Sync(t.Context(), tgHandle, Meta{Name: "X", Vis: config.Private})
	if err == nil || !strings.Contains(err.Error(), "pocket is down") {
		t.Fatalf("expected the declaration error, got %v", err)
	}
	if strings.Contains(err.Error(), "undo") {
		t.Errorf("a missing pocket record counts as undone: %v", err)
	}
	want := []string{"org.tangled.repo.getRepoByName", "com.bad-example.pocket.getRecord", "org.tangled.repo.createRepo", "com.bad-example.pocket.putRecord", "com.bad-example.pocket.deleteRecord", "org.tangled.repo.deleteRepo"}
	if got := f.log(); !slices.Equal(got, want) {
		t.Fatalf("calls: got %v want %v", got, want)
	}
	if got := f.aud("com.bad-example.pocket.deleteRecord"); got != "did:web:pocket.test#tangled_pocket" {
		t.Errorf("pocket deleteRecord aud %q", got)
	}
	if del := f.body(t, "com.bad-example.pocket.deleteRecord"); del["collection"] != "org.tangled.repo.declaration" || del["rkey"] != "x" {
		t.Errorf("pocket deleteRecord body %v", del)
	}
}

// a declaration that runs out of time must still have its knot repo undone,
// the undo cannot ride on the context that just expired
func TestTangledSyncUndoOutlivesTheDeadline(t *testing.T) {
	f := newTgFake(t, nil)
	f.handle = func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/xrpc/") {
		case "org.tangled.repo.getRepoByName":
			tgNotFound(w)
		case "com.bad-example.pocket.getRecord":
			tgPocketEmpty(w)
		case "org.tangled.repo.createRepo":
			writeJSON(w, map[string]string{"did": tgRepoDID})
		case "com.atproto.repo.createRecord":
			<-r.Context().Done()
		case "org.tangled.repo.deleteRepo":
			writeJSON(w, map[string]string{})
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := f.forge().Sync(ctx, tgHandle, Meta{Name: "x", Vis: config.Public}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected the deadline, got %v", err)
	}
	if got := f.log(); !slices.Contains(got, "org.tangled.repo.deleteRepo") {
		t.Fatalf("deleteRepo never reached the knot: %v", got)
	}
}

func TestTangledSyncUndoesCreateWhenDeclarationFails(t *testing.T) {
	f := newTgFake(t, nil)
	f.handle = func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/xrpc/") {
		case "org.tangled.repo.getRepoByName":
			tgNotFound(w)
		case "com.bad-example.pocket.getRecord":
			tgPocketEmpty(w)
		case "org.tangled.repo.createRepo":
			writeJSON(w, map[string]string{"did": tgRepoDID})
		case "com.atproto.repo.createRecord":
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":"InvalidRequest","message":"record exists"}`)
		case "org.tangled.repo.deleteRepo":
			writeJSON(w, map[string]string{})
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
	err := f.forge().Sync(t.Context(), tgHandle, Meta{Name: "x", Vis: config.Public})
	if err == nil || !strings.Contains(err.Error(), "record exists") {
		t.Fatalf("expected the declaration error, got %v", err)
	}
	want := []string{"org.tangled.repo.getRepoByName", "com.bad-example.pocket.getRecord", "org.tangled.repo.createRepo", "com.atproto.repo.createRecord", "org.tangled.repo.deleteRepo"}
	if got := f.log(); !slices.Equal(got, want) {
		t.Fatalf("calls: got %v want %v", got, want)
	}
	if del := f.body(t, "org.tangled.repo.deleteRepo"); del["repo"] != tgRepoDID {
		t.Errorf("deleteRepo body %v", del)
	}
}

func TestTangledSyncMapsTakenNameToErrExists(t *testing.T) {
	f := newTgFake(t, nil)
	f.handle = func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/xrpc/") {
		case "org.tangled.repo.getRepoByName":
			tgNotFound(w)
		case "com.bad-example.pocket.getRecord":
			tgPocketEmpty(w)
		case "org.tangled.repo.createRepo":
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":"RepoExists","message":"name taken"}`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
	err := f.forge().Sync(t.Context(), tgHandle, Meta{Name: "x"})
	if !errors.Is(err, ErrExists) {
		t.Fatalf("expected ErrExists, got %v", err)
	}
	// sync retries once and then reports this, so it has to say why a
	// repo the lookup missed still holds the name
	if !strings.Contains(err.Error(), "no declaration") {
		t.Errorf("error does not explain the taken name: %v", err)
	}
}

// the appview drops a private repo once its index lease runs out, its
// declaration in pocket still holds the name and leads to the repo
func TestTangledSyncFindsPrivateRepoTheAppviewHides(t *testing.T) {
	f := newTgFake(t, nil)
	f.handle = func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/xrpc/") {
		case "org.tangled.repo.getRepoByName":
			tgNotFound(w)
		case "com.bad-example.pocket.getRecord":
			tgPocketHeld(w)
		case "com.atproto.repo.getRecord":
			if q := r.URL.Query(); q.Get("repo") != tgRepoDID || q.Get("collection") != "org.tangled.repo.manifest" || q.Get("rkey") != "self" {
				t.Errorf("getRecord query %v", q)
			}
			tgKnotManifest(w, tgManifestOf("old", "private"))
		case "org.tangled.space.refreshLease":
			writeJSON(w, map[string]any{"leases": []any{}})
		case "com.atproto.repo.putRecord":
			writeJSON(w, map[string]string{"uri": "at://" + tgRepoDID + "/org.tangled.repo.manifest/self", "cid": "bafynew"})
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
	desc := "new"
	if err := f.forge().Sync(t.Context(), tgHandle, Meta{Name: "X", Desc: &desc, Vis: config.Private}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"org.tangled.repo.getRepoByName", "com.bad-example.pocket.getRecord",
		"com.atproto.repo.getRecord", "org.tangled.space.refreshLease",
		"com.atproto.repo.getRecord", "com.atproto.repo.putRecord",
	}
	if got := f.log(); !slices.Equal(got, want) {
		t.Fatalf("calls: got %v want %v", got, want)
	}
	if got := f.aud("com.atproto.repo.getRecord"); got != tgRepoDID {
		t.Errorf("private manifest read with aud %q", got)
	}
	if got := f.aud("org.tangled.space.refreshLease"); got != tgRepoDID {
		t.Errorf("refreshLease aud %q", got)
	}
	if put := f.body(t, "com.atproto.repo.putRecord"); put["repo"] != tgRepoDID {
		t.Errorf("putRecord body %v", put)
	}
}

func TestTangledSyncRefusesNameHeldInPocket(t *testing.T) {
	other := tgManifestOf("d", "private")
	other["declaration"] = map[string]string{"name": "y", "owner": tgOwner}
	stranger := tgManifestOf("d", "private")
	stranger["declaration"] = map[string]string{"name": "x", "owner": "did:plc:mallory"}
	for _, tt := range []struct {
		name string
		vis  config.Visibility
		knot func(w http.ResponseWriter)
	}{
		// the repo exists and is private, a public config must not create a second one
		{"private repo, public config", config.Public, func(w http.ResponseWriter) { tgKnotManifest(w, tgManifestOf("d", "private")) }},
		// the declaration outlived its repo, the name is still not free
		{"repo gone from its knot", config.Private, func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"RepoNotFound","message":"no such repo"}`)
		}},
		{"manifest names another repo", config.Private, func(w http.ResponseWriter) { tgKnotManifest(w, other) }},
		{"manifest names another owner", config.Private, func(w http.ResponseWriter) { tgKnotManifest(w, stranger) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newTgFake(t, nil)
			f.handle = func(w http.ResponseWriter, r *http.Request) {
				switch strings.TrimPrefix(r.URL.Path, "/xrpc/") {
				case "org.tangled.repo.getRepoByName":
					tgNotFound(w)
				case "com.bad-example.pocket.getRecord":
					tgPocketHeld(w)
				case "com.atproto.repo.getRecord":
					tt.knot(w)
				case "org.tangled.space.refreshLease":
					writeJSON(w, map[string]any{"leases": []any{}})
				default:
					t.Errorf("unexpected %s", r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			}
			desc := "d"
			if err := f.forge().Sync(t.Context(), tgHandle, Meta{Name: "x", Desc: &desc, Vis: tt.vis}); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

// without pocket's answer a free name cannot be told from a hidden one
func TestTangledSyncFailsWhenPocketCannotBeRead(t *testing.T) {
	for _, vis := range []config.Visibility{config.Public, config.Private} {
		f := newTgFake(t, nil)
		f.handle = func(w http.ResponseWriter, r *http.Request) {
			switch strings.TrimPrefix(r.URL.Path, "/xrpc/") {
			case "org.tangled.repo.getRepoByName":
				tgNotFound(w)
			case "com.bad-example.pocket.getRecord":
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, "<html>gone</html>")
			default:
				t.Errorf("%v: unexpected %s", vis, r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			}
		}
		if err := f.forge().Sync(t.Context(), tgHandle, Meta{Name: "x", Vis: vis}); err == nil {
			t.Errorf("%v: expected an error", vis)
		}
	}
}

func TestTangledSyncOnlyRecordNotFoundMeansMissing(t *testing.T) {
	f := newTgFake(t, nil)
	f.handle = func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimPrefix(r.URL.Path, "/xrpc/") != "org.tangled.repo.getRepoByName" {
			t.Errorf("unexpected %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, "<html>not here</html>")
	}
	if err := f.forge().Sync(t.Context(), tgHandle, Meta{Name: "x"}); err == nil {
		t.Fatal("expected an error for a 404 that is not RecordNotFound")
	}
}

func TestTangledSyncNoopWhenUpToDate(t *testing.T) {
	f := newTgFake(t, nil)
	f.handle = func(w http.ResponseWriter, r *http.Request) { f.tgFound(w, tgManifestOf("d", "")) }
	desc := "d"
	if err := f.forge().Sync(t.Context(), tgHandle, Meta{Name: "x", Desc: &desc, Vis: config.Public}); err != nil {
		t.Fatal(err)
	}
	if got := f.log(); !slices.Equal(got, []string{"org.tangled.repo.getRepoByName"}) {
		t.Fatalf("calls: got %v", got)
	}
}

func TestTangledSyncUpdatesDescription(t *testing.T) {
	for _, tt := range []struct {
		name       string
		have, want string
		visibility string
	}{
		{"set on public", "old", "new", ""},
		{"set on private", "", "new", "private"},
		{"clear", "old", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newTgFake(t, nil)
			f.handle = func(w http.ResponseWriter, r *http.Request) {
				switch strings.TrimPrefix(r.URL.Path, "/xrpc/") {
				case "org.tangled.repo.getRepoByName":
					f.tgFound(w, tgManifestOf(tt.have, tt.visibility))
				case "com.atproto.repo.getRecord":
					q := r.URL.Query()
					if q.Get("repo") != tgRepoDID || q.Get("collection") != "org.tangled.repo.manifest" || q.Get("rkey") != "self" {
						t.Errorf("getRecord query %v", q)
					}
					live := tgManifestOf(tt.have, tt.visibility)
					// older manifests carry defaultBranch, which the knot refuses on
					// a write, and the web app drops empty values
					live["defaultBranch"] = "main"
					live["topics"] = []string{}
					live["website"] = ""
					tgKnotManifest(w, live)
				case "com.atproto.repo.putRecord":
					writeJSON(w, map[string]string{"uri": "at://" + tgRepoDID + "/org.tangled.repo.manifest/self", "cid": "bafynew"})
				default:
					t.Errorf("unexpected %s", r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			}
			vis := config.Public
			if tt.visibility == "private" {
				vis = config.Private
			}
			if err := f.forge().Sync(t.Context(), tgHandle, Meta{Name: "x", Desc: &tt.want, Vis: vis}); err != nil {
				t.Fatal(err)
			}
			want := []string{"org.tangled.repo.getRepoByName", "com.atproto.repo.getRecord", "com.atproto.repo.putRecord"}
			if got := f.log(); !slices.Equal(got, want) {
				t.Fatalf("calls: got %v want %v", got, want)
			}
			if got := f.aud("com.atproto.repo.putRecord"); got != tgRepoDID {
				t.Errorf("putRecord aud %q", got)
			}
			// a public manifest is read without a token, a private one needs it
			if got, private := f.authOf("com.atproto.repo.getRecord"), tt.visibility == "private"; (got != "") != private {
				t.Errorf("getRecord authorization %q for private=%v", got, private)
			}
			put := f.body(t, "com.atproto.repo.putRecord")
			record, _ := put["record"].(map[string]any)
			if put["repo"] != tgRepoDID || put["collection"] != "org.tangled.repo.manifest" || put["rkey"] != "self" || put["swapRecord"] != "bafyknot" {
				t.Errorf("putRecord body %v", put)
			}
			if got, ok := record["description"]; tt.want == "" && ok || tt.want != "" && got != tt.want {
				t.Errorf("description %v, want %q", got, tt.want)
			}
			if _, ok := record["x-tngl-editor"]; ok {
				t.Errorf("record keeps x-tngl-editor: %v", record)
			}
			if record["spindle"] != "did:web:spindle.test" || record["contributionPolicy"] != "anyone" {
				t.Errorf("record dropped fields: %v", record)
			}
			for _, k := range []string{"defaultBranch", "topics", "website"} {
				if _, ok := record[k]; ok {
					t.Errorf("record keeps %s, which the knot refuses: %v", k, record)
				}
			}
		})
	}
}

func TestTangledSyncRefusesVisibilityChange(t *testing.T) {
	for _, tt := range []struct {
		have string
		want config.Visibility
	}{
		{"", config.Private},
		{"public", config.Private},
		{"private", config.Public},
	} {
		f := newTgFake(t, nil)
		f.handle = func(w http.ResponseWriter, r *http.Request) {
			if strings.TrimPrefix(r.URL.Path, "/xrpc/") != "org.tangled.repo.getRepoByName" {
				t.Errorf("unexpected %s", r.URL.Path)
			}
			f.tgFound(w, tgManifestOf("d", tt.have))
		}
		desc := "other"
		if err := f.forge().Sync(t.Context(), tgHandle, Meta{Name: "x", Desc: &desc, Vis: tt.want}); err == nil {
			t.Errorf("visibility %q to %v: expected an error", tt.have, tt.want)
		}
	}
}

func TestNewTangledRejectsOtherDomains(t *testing.T) {
	if _, err := newTangled("t", "tangled.example.com"); err == nil {
		t.Fatal("expected an error for a domain other than tangled.org")
	}
	g, err := newTangled("t", "Tangled.org")
	if err != nil {
		t.Fatal(err)
	}
	if g.knot != "knot1.tangled.sh" || g.appview != "https://api.tangled.org" {
		t.Fatalf("hosted defaults: knot %q appview %q", g.knot, g.appview)
	}
}
