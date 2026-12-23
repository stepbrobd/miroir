package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"ysun.co/miroir/config"
)

// the hosted tangled instance, the same constants tangled's own web app and
// cli fall back to, tangled.org itself serves neither the appview nor a knot
const (
	tangledDomain     = "tangled.org"
	tangledAppview    = "https://api.tangled.org"
	tangledAppviewDID = "did:web:api.tangled.org"
	tangledPocket     = "https://api.tangled.org"
	tangledPocketDID  = "did:web:tangled.org#tangled_pocket"
	tangledKnot       = "knot1.tangled.sh"
	plcDirectory      = "https://plc.directory"
)

const (
	tgManifestNSID    = "org.tangled.repo.manifest"
	tgDeclarationNSID = "org.tangled.repo.declaration"
)

// tgUndoTimeout bounds the cleanup after a failed create, which runs after
// the sync's own deadline may have passed
const tgUndoTimeout = 30 * time.Second

// tgForge syncs to tangled with an app password
// one forge serves a whole sync run, so it logs in once and shares the
// session across repos, the pds rate limits createSession per account
type tgForge struct {
	hc                  *http.Client
	res                 resolver
	password            string
	appview, appviewDID string // reads repos by owner and name
	pocket, pocketDID   string // holds the declarations of private repos
	knot                string // host new repos are created on
	now                 func() time.Time

	mu   sync.Mutex
	sess *atSession
	err  error // a refused login, kept so later repos do not log in again
}

type atSession struct {
	user   string
	did    string
	pds    string
	access string
}

func newTangled(token, domain string) (*tgForge, error) {
	if !strings.EqualFold(domain, tangledDomain) {
		return nil, fmt.Errorf("tangled: only %s is supported, got %q", tangledDomain, domain)
	}
	hc := &http.Client{}
	return &tgForge{
		hc: hc,
		res: resolver{
			hc:        hc,
			plc:       plcDirectory,
			lookupTXT: net.DefaultResolver.LookupTXT,
			handleURL: func(handle string) string { return "https://" + handle + "/.well-known/atproto-did" },
			webURL:    func(host string) string { return "https://" + host + "/.well-known/did.json" },
		},
		password:   token,
		appview:    tangledAppview,
		appviewDID: tangledAppviewDID,
		pocket:     tangledPocket,
		pocketDID:  tangledPocketDID,
		knot:       tangledKnot,
		now:        time.Now,
	}, nil
}

func (g *tgForge) login(ctx context.Context, user string) (*atSession, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sess != nil {
		if g.sess.user != user {
			return nil, fmt.Errorf("session belongs to %s, not %s", g.sess.user, user)
		}
		return g.sess, nil
	}
	if g.err != nil {
		return nil, g.err
	}
	s, err := g.newSession(ctx, user)
	if err != nil {
		// only a canceled or timed out attempt is left for the next repo, any
		// other failure would repeat for every repo and burn the rate limit
		if ctx.Err() == nil {
			g.err = err
		}
		return nil, err
	}
	g.sess = s
	return s, nil
}

func (g *tgForge) newSession(ctx context.Context, user string) (*atSession, error) {
	acct, err := g.res.resolve(ctx, user)
	if err != nil {
		return nil, err
	}
	var out struct {
		AccessJwt string `json:"accessJwt"`
		DID       string `json:"did"`
	}
	in := map[string]string{"identifier": acct.did, "password": g.password}
	if err := xrpc(ctx, g.hc, acct.pds, "com.atproto.server.createSession", "", nil, in, &out); err != nil {
		return nil, err
	}
	if out.DID != acct.did {
		return nil, fmt.Errorf("pds %s logged in %s, want %s", acct.pds, out.DID, acct.did)
	}
	if out.AccessJwt == "" {
		return nil, fmt.Errorf("pds %s returned no access token", acct.pds)
	}
	return &atSession{user: user, did: acct.did, pds: acct.pds, access: out.AccessJwt}, nil
}

// serviceAuth mints a token for one call of lxm at aud, knots accept each
// token once, so every call mints its own
func (g *tgForge) serviceAuth(ctx context.Context, s *atSession, aud, lxm string) (string, error) {
	var out struct {
		Token string `json:"token"`
	}
	params := url.Values{"aud": {aud}, "lxm": {lxm}}
	if err := xrpc(ctx, g.hc, s.pds, "com.atproto.server.getServiceAuth", s.access, params, nil, &out); err != nil {
		return "", err
	}
	if out.Token == "" {
		return "", fmt.Errorf("getServiceAuth for %s returned no token", lxm)
	}
	return out.Token, nil
}

// call sends one xrpc call to host with a fresh service token for aud
func (g *tgForge) call(ctx context.Context, s *atSession, host, aud, nsid string, params url.Values, in, out any) error {
	token, err := g.serviceAuth(ctx, s, aud, nsid)
	if err != nil {
		return err
	}
	return xrpc(ctx, g.hc, host, nsid, token, params, in, out)
}

// knotDID is the did:web of a knot host, a port is percent encoded
func knotDID(host string) string { return "did:web:" + strings.ReplaceAll(host, ":", "%3A") }

// pocketMissing reports pocket's answer for a record it does not hold, it
// names the miss RecordNotFound or NotFound and its status varies
func pocketMissing(err error) bool { return xrpcNamed(err, "RecordNotFound", "NotFound") }

func (g *tgForge) Sync(ctx context.Context, user string, m Meta) error {
	s, err := g.login(ctx, user)
	if err != nil {
		return fmt.Errorf("tangled login: %w", err)
	}
	repo, err := g.lookup(ctx, s, m.Name)
	if err != nil {
		return err
	}
	if repo == nil {
		return g.create(ctx, s, m)
	}
	return g.reconcile(ctx, s, repo, m)
}

type tgRepo struct {
	did         string
	knot        string
	private     bool
	description string
}

// lookup finds the repo through the appview, or through its declaration in
// pocket when the appview does not list it, nil means the name is free
func (g *tgForge) lookup(ctx context.Context, s *atSession, name string) (*tgRepo, error) {
	r, err := g.listed(ctx, s, name)
	if r != nil || err != nil {
		return r, err
	}
	return g.hidden(ctx, s, name)
}

// listed reads the repo through the appview, the call is authenticated so
// the owner also sees private repos
func (g *tgForge) listed(ctx context.Context, s *atSession, name string) (*tgRepo, error) {
	var out struct {
		URI   string `json:"uri"`
		Knot  string `json:"knot"`
		Value struct {
			Description string `json:"description"`
			Visibility  string `json:"visibility"`
		} `json:"value"`
	}
	params := url.Values{"owner": {s.did}, "name": {name}}
	err := g.call(ctx, s, g.appview, g.appviewDID, "org.tangled.repo.getRepoByName", params, nil, &out)
	// only the appview's own answer means unlisted, a bare 404 from a moved
	// endpoint must not lead to a create
	if xrpcIs(err, http.StatusNotFound, "RecordNotFound") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rest, ok := strings.CutPrefix(out.URI, "at://")
	did, _, _ := strings.Cut(rest, "/")
	if !ok || !strings.HasPrefix(did, "did:") {
		return nil, fmt.Errorf("tangled: %s: unexpected manifest uri %q", name, out.URI)
	}
	if out.Knot == "" || strings.ContainsAny(out.Knot, "/?#@ ") {
		return nil, fmt.Errorf("tangled: %s: unexpected knot %q", name, out.Knot)
	}
	private, err := tgPrivate(name, out.Value.Visibility)
	if err != nil {
		return nil, err
	}
	return &tgRepo{did: did, knot: out.Knot, private: private, description: out.Value.Description}, nil
}

func tgPrivate(name, visibility string) (bool, error) {
	switch visibility {
	case "", "public":
		return false, nil
	case "private":
		return true, nil
	}
	return false, fmt.Errorf("tangled: %s: unknown visibility %q", name, visibility)
}

// hidden finds a repo through its declaration in pocket, the appview stops
// listing a private repo once its index lease runs out, and pocket keeps the
// name regardless, so a name held there is never free
// pocket failing to answer fails the sync, it cannot tell a free name from a
// hidden one
func (g *tgForge) hidden(ctx context.Context, s *atSession, name string) (*tgRepo, error) {
	var held struct {
		Value struct {
			Repo string `json:"repo"`
		} `json:"value"`
	}
	params := url.Values{"collection": {tgDeclarationNSID}, "rkey": {strings.ToLower(name)}}
	err := g.call(ctx, s, g.pocket, g.pocketDID, "com.bad-example.pocket.getRecord", params, nil, &held)
	if pocketMissing(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("tangled: %s: read its pocket declaration: %w", name, err)
	}
	did := held.Value.Repo
	if !strings.HasPrefix(did, "did:") {
		return nil, fmt.Errorf("tangled: %s: pocket declaration names no repo", name)
	}
	doc, err := g.res.document(ctx, did)
	if err != nil {
		return nil, fmt.Errorf("tangled: %s: %w", name, err)
	}
	knot, err := doc.knot()
	if err != nil {
		return nil, fmt.Errorf("tangled: %s: repo %s: %w", name, did, err)
	}
	r := &tgRepo{did: did, knot: knot, private: true}
	raw, _, err := g.manifest(ctx, s, r)
	if xrpcIs(err, http.StatusNotFound, "RepoNotFound") {
		return nil, fmt.Errorf("tangled: %s is declared for repo %s, which its knot %s does not have", name, did, knot)
	}
	if err != nil {
		return nil, err
	}
	var v struct {
		Declaration struct {
			Owner string `json:"owner"`
			Name  string `json:"name"`
		} `json:"declaration"`
		Description string `json:"description"`
		Visibility  string `json:"visibility"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("tangled: %s: manifest of %s: %w", name, did, err)
	}
	// a manifest can name any owner, so the declaration only counts when the
	// repo it points at claims it back
	if v.Declaration.Owner != s.did || !strings.EqualFold(v.Declaration.Name, name) {
		return nil, fmt.Errorf("tangled: %s is declared for repo %s, whose manifest names %s/%s", name, did, v.Declaration.Owner, v.Declaration.Name)
	}
	if r.private, err = tgPrivate(name, v.Visibility); err != nil {
		return nil, err
	}
	r.description = v.Description
	if r.private {
		if err := g.refreshLease(ctx, s, r); err != nil {
			return nil, fmt.Errorf("tangled: %s: refresh its index lease: %w", name, err)
		}
	}
	return r, nil
}

// refreshLease renews the appview's lease on a private repo, without one the
// appview stops listing it
func (g *tgForge) refreshLease(ctx context.Context, s *atSession, r *tgRepo) error {
	return g.call(ctx, s, "https://"+r.knot, r.did, "org.tangled.space.refreshLease", nil, map[string]string{"repo": r.did}, nil)
}

// create follows tangled's web app: the knot makes the repo, the owner's
// declaration claims its name, on the pds when public and in pocket when
// private so the name stays hidden, and a private repo gets its index lease
func (g *tgForge) create(ctx context.Context, s *atSession, m Meta) error {
	private := m.Vis == config.Private
	createdAt := g.now().UTC().Format("2006-01-02T15:04:05.000Z")
	in := struct {
		Name        string `json:"name"`
		CreatedAt   string `json:"createdAt"`
		Description string `json:"description,omitempty"`
		Private     bool   `json:"private,omitempty"`
	}{m.Name, createdAt, descOrEmpty(m.Desc), private}
	var out struct {
		DID string `json:"did"`
	}
	err := g.call(ctx, s, "https://"+g.knot, knotDID(g.knot), "org.tangled.repo.createRepo", nil, in, &out)
	if xrpcIs(err, http.StatusConflict, "") {
		// the lookup found no declaration, so a create raced this one or an
		// interrupted one left its repo on the knot without a declaration
		return fmt.Errorf("tangled: knot %s already has a repo named %s that no declaration claims, an interrupted create can leave one behind: %w", g.knot, m.Name, ErrExists)
	}
	if err != nil {
		return err
	}
	if !strings.HasPrefix(out.DID, "did:") {
		return fmt.Errorf("tangled: knot %s returned no repo did for %s", g.knot, m.Name)
	}

	rkey := strings.ToLower(m.Name)
	decl := map[string]string{"$type": tgDeclarationNSID, "repo": out.DID, "createdAt": createdAt}
	if err := g.declare(ctx, s, rkey, decl, private); err != nil {
		return errors.Join(fmt.Errorf("tangled: declare %s: %w", m.Name, err), g.undo(ctx, s, m.Name, out.DID, private))
	}
	if private {
		if err := g.refreshLease(ctx, s, &tgRepo{did: out.DID, knot: g.knot}); err != nil {
			return fmt.Errorf("tangled: created %s but refreshing its index lease failed: %w", m.Name, err)
		}
	}
	return nil
}

func (g *tgForge) declare(ctx context.Context, s *atSession, rkey string, decl map[string]string, private bool) error {
	if private {
		in := map[string]any{"collection": tgDeclarationNSID, "rkey": rkey, "record": decl}
		return g.call(ctx, s, g.pocket, g.pocketDID, "com.bad-example.pocket.putRecord", nil, in, nil)
	}
	in := map[string]any{"repo": s.did, "collection": tgDeclarationNSID, "rkey": rkey, "record": decl}
	return xrpc(ctx, g.hc, s.pds, "com.atproto.repo.createRecord", s.access, nil, in, nil)
}

// undo removes a repo whose declaration failed, without one it is unreachable
// by name and holds the name on the knot
// it runs on its own clock, so a declaration that ran out of time is undone too
func (g *tgForge) undo(ctx context.Context, s *atSession, name, did string, private bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tgUndoTimeout)
	defer cancel()
	var errs []error
	// a failed pocket write can still land and hold the name
	if private {
		pin := map[string]string{"collection": tgDeclarationNSID, "rkey": strings.ToLower(name)}
		if err := g.call(ctx, s, g.pocket, g.pocketDID, "com.bad-example.pocket.deleteRecord", nil, pin, nil); err != nil && !pocketMissing(err) {
			errs = append(errs, fmt.Errorf("tangled: undo pocket declaration of %s: %w", name, err))
		}
	}
	if err := g.call(ctx, s, "https://"+g.knot, knotDID(g.knot), "org.tangled.repo.deleteRepo", nil, map[string]string{"repo": did}, nil); err != nil {
		errs = append(errs, fmt.Errorf("tangled: undo knot repo %s: %w", did, err))
	}
	return errors.Join(errs...)
}

// reconcile syncs the description, visibility is fixed at creation: the knot
// refuses to make a public repo private, and making a private one public
// publishes it for good, which miroir leaves to the owner
// tangled has no archive state, so Archived is not synced
func (g *tgForge) reconcile(ctx context.Context, s *atSession, r *tgRepo, m Meta) error {
	switch want := m.Vis == config.Private; {
	case want && !r.private:
		return fmt.Errorf("tangled: %s is public and the config says private, tangled cannot make a public repo private", m.Name)
	case !want && r.private:
		return fmt.Errorf("tangled: %s is private and the config says public, publishing cannot be undone so do it on tangled.org", m.Name)
	}
	desc := descOrEmpty(m.Desc)
	if r.description == desc {
		return nil
	}
	return g.describe(ctx, s, r, desc)
}

// manifest reads the live manifest from the repo's knot with its cid, a
// private one with a token for the repo
func (g *tgForge) manifest(ctx context.Context, s *atSession, r *tgRepo) (json.RawMessage, string, error) {
	host := "https://" + r.knot
	params := url.Values{"repo": {r.did}, "collection": {tgManifestNSID}, "rkey": {"self"}}
	var cur struct {
		CID   string          `json:"cid"`
		Value json.RawMessage `json:"value"`
	}
	var err error
	if r.private {
		err = g.call(ctx, s, host, r.did, "com.atproto.repo.getRecord", params, nil, &cur)
	} else {
		err = xrpc(ctx, g.hc, host, "com.atproto.repo.getRecord", "", params, nil, &cur)
	}
	if err != nil {
		return nil, "", err
	}
	if cur.CID == "" || len(cur.Value) == 0 {
		return nil, "", fmt.Errorf("tangled: knot %s returned no manifest for %s", r.knot, r.did)
	}
	return cur.Value, cur.CID, nil
}

// describe rewrites the manifest on the knot with a new description
// the live record is read first for the cid the write swaps against, the
// appview copy can lag behind the knot
func (g *tgForge) describe(ctx context.Context, s *atSession, r *tgRepo, desc string) error {
	raw, cid, err := g.manifest(ctx, s, r)
	if err != nil {
		return err
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal(raw, &record); err != nil || record == nil {
		return fmt.Errorf("tangled: knot %s returned a manifest for %s that is not an object", r.knot, r.did)
	}
	// every other field goes back as it was, but the knot stamps the editor
	// itself and refuses the defaultBranch older manifests still carry, and
	// empty values are dropped as tangled's web app drops them
	for k, v := range record {
		if k == "x-tngl-editor" || k == "defaultBranch" || emptyJSON(v) {
			delete(record, k)
		}
	}
	if desc == "" {
		delete(record, "description")
	} else {
		b, err := json.Marshal(desc)
		if err != nil {
			return err
		}
		record["description"] = b
	}
	in := map[string]any{"repo": r.did, "collection": tgManifestNSID, "rkey": "self", "swapRecord": cid, "record": record}
	return g.call(ctx, s, "https://"+r.knot, r.did, "com.atproto.repo.putRecord", nil, in, nil)
}

// emptyJSON reports an empty string, an empty array or null
func emptyJSON(v json.RawMessage) bool {
	var s string
	if json.Unmarshal(v, &s) == nil {
		return s == ""
	}
	var a []json.RawMessage
	return json.Unmarshal(v, &a) == nil && len(a) == 0
}
