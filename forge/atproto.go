package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// the small part of atproto the tangled forge needs, on net/http alone:
// resolving an account to its pds and JSON xrpc calls

// xrpcError is a non-2xx xrpc answer, Name and Message come from its JSON body
type xrpcError struct {
	Status  int
	Name    string `json:"error"`
	Message string `json:"message"`
}

func (e *xrpcError) Error() string {
	switch {
	case e.Name != "" && e.Message != "":
		return fmt.Sprintf("%s: %s (http %d)", e.Name, e.Message, e.Status)
	case e.Name != "":
		return fmt.Sprintf("%s (http %d)", e.Name, e.Status)
	default:
		return fmt.Sprintf("http %d", e.Status)
	}
}

// xrpcIs reports whether err is an xrpc answer with status and, when name is
// set, that error name
func xrpcIs(err error, status int, name string) bool {
	xe, ok := errors.AsType[*xrpcError](err)
	return ok && xe.Status == status && (name == "" || xe.Name == name)
}

// xrpcNamed reports whether err is a 4xx xrpc answer with one of names, for
// services whose status for an error is not fixed
func xrpcNamed(err error, names ...string) bool {
	xe, ok := errors.AsType[*xrpcError](err)
	return ok && xe.Status >= 400 && xe.Status < 500 && slices.Contains(names, xe.Name)
}

// xrpcResponseLimit caps a decoded answer, the knot host comes from a server
const xrpcResponseLimit = 1 << 20

// xrpc calls nsid on host, a non-nil in makes it a JSON procedure and nil a
// query, out is decoded when non-nil and token is sent as a bearer credential
// when set
// errors never carry the request body, which holds the password on login
func xrpc(ctx context.Context, hc *http.Client, host, nsid, token string, params url.Values, in, out any) error {
	u := strings.TrimRight(host, "/") + "/xrpc/" + nsid
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	method, body := http.MethodGet, io.Reader(nil)
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("%s: encode request: %w", nsid, err)
		}
		method, body = http.MethodPost, bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return fmt.Errorf("%s: %w", nsid, err)
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// a followed redirect resends the body, the password on login, and on the
	// same host the token, to wherever it points, plain http included
	c := *hc
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", nsid, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		xe := &xrpcError{Status: resp.StatusCode}
		// a body that is not an xrpc error, such as an html 404, leaves the
		// name empty, and the status alone still describes the failure
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(xe)
		return fmt.Errorf("%s: %w", nsid, xe)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, xrpcResponseLimit)).Decode(out); err != nil {
		return fmt.Errorf("%s: decode response: %w", nsid, err)
	}
	return nil
}

// resolver maps an atproto handle or did to the account's did and pds
// the url builders and the dns lookup are fields so tests can serve them
type resolver struct {
	hc        *http.Client
	plc       string // did:plc directory
	lookupTXT func(ctx context.Context, name string) ([]string, error)
	handleURL func(handle string) string // the https well-known of a handle
	webURL    func(host string) string   // the did.json of a did:web
}

type account struct {
	did string
	pds string
}

// resolve takes a handle or a did, a handle only counts when the did document
// it resolves to claims it back
func (r resolver) resolve(ctx context.Context, user string) (account, error) {
	did, handle := user, ""
	if !strings.HasPrefix(user, "did:") {
		handle = strings.ToLower(user)
		var err error
		if did, err = r.handleDID(ctx, handle); err != nil {
			return account{}, err
		}
	}
	doc, err := r.document(ctx, did)
	if err != nil {
		return account{}, err
	}
	if handle != "" && !slices.ContainsFunc(doc.AlsoKnownAs, func(aka string) bool {
		return strings.EqualFold(aka, "at://"+handle)
	}) {
		return account{}, fmt.Errorf("handle %s resolves to %s, whose did document does not claim it", handle, did)
	}
	pds, err := doc.pds()
	if err != nil {
		return account{}, fmt.Errorf("%s: %w", did, err)
	}
	return account{did: did, pds: pds}, nil
}

// handleDID tries the dns record first and the https well-known second
func (r resolver) handleDID(ctx context.Context, handle string) (string, error) {
	did, dnsErr := r.handleDNS(ctx, handle)
	if dnsErr == nil {
		return did, nil
	}
	did, webErr := r.handleWeb(ctx, handle)
	if webErr == nil {
		return did, nil
	}
	return "", fmt.Errorf("resolve handle %s: %w", handle, errors.Join(dnsErr, webErr))
}

func (r resolver) handleDNS(ctx context.Context, handle string) (string, error) {
	records, err := r.lookupTXT(ctx, "_atproto."+handle)
	if err != nil {
		return "", fmt.Errorf("dns: %w", err)
	}
	var dids []string
	for _, rec := range records {
		if did, ok := strings.CutPrefix(rec, "did="); ok && !slices.Contains(dids, did) {
			dids = append(dids, did)
		}
	}
	switch len(dids) {
	case 0:
		return "", errors.New("dns: no did= record")
	case 1:
		return dids[0], nil
	default:
		return "", fmt.Errorf("dns: conflicting records %v", dids)
	}
}

func (r resolver) handleWeb(ctx context.Context, handle string) (string, error) {
	body, err := r.get(ctx, r.handleURL(handle), 1<<10)
	if err != nil {
		return "", fmt.Errorf("https: %w", err)
	}
	did := strings.TrimSpace(string(body))
	if !strings.HasPrefix(did, "did:") {
		return "", fmt.Errorf("https: %q is not a did", did)
	}
	return did, nil
}

func (r resolver) document(ctx context.Context, did string) (didDocument, error) {
	var u string
	switch {
	case strings.HasPrefix(did, "did:plc:"):
		u = r.plc + "/" + did
	case strings.HasPrefix(did, "did:web:"):
		host := strings.TrimPrefix(did, "did:web:")
		// atproto accounts only use bare hostname did:web, no port or path
		if host == "" || strings.ContainsAny(host, ":/%") {
			return didDocument{}, fmt.Errorf("unsupported did:web %s", did)
		}
		u = r.webURL(host)
	default:
		return didDocument{}, fmt.Errorf("unsupported did method in %s", did)
	}
	body, err := r.get(ctx, u, 1<<20)
	if err != nil {
		return didDocument{}, fmt.Errorf("did document of %s: %w", did, err)
	}
	var doc didDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return didDocument{}, fmt.Errorf("did document of %s: %w", did, err)
	}
	if doc.ID != did {
		return didDocument{}, fmt.Errorf("did document of %s names %s", did, doc.ID)
	}
	return doc, nil
}

func (r resolver) get(ctx context.Context, u string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := r.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: http %d", u, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

type didService struct {
	ID              string `json:"id"`
	Type            string `json:"type"`
	ServiceEndpoint string `json:"serviceEndpoint"`
}

type didDocument struct {
	ID          string       `json:"id"`
	AlsoKnownAs []string     `json:"alsoKnownAs"`
	Service     []didService `json:"service"`
}

// pds returns the account's pds endpoint, which the app password is sent to,
// so only https is accepted
func (d didDocument) pds() (string, error) {
	for _, s := range d.Service {
		if (s.ID != "#atproto_pds" && s.ID != d.ID+"#atproto_pds") || s.Type != "AtprotoPersonalDataServer" {
			continue
		}
		u, err := url.Parse(s.ServiceEndpoint)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return "", fmt.Errorf("pds endpoint %q is not an https url", s.ServiceEndpoint)
		}
		return strings.TrimRight(s.ServiceEndpoint, "/"), nil
	}
	return "", errors.New("did document names no pds")
}

// knot returns the host of a tangled repo's knot, tokens for the repo are
// sent there, so only https is accepted
func (d didDocument) knot() (string, error) {
	for _, s := range d.Service {
		if s.ID != "#tangled_knot" && s.ID != d.ID+"#tangled_knot" {
			continue
		}
		u, err := url.Parse(s.ServiceEndpoint)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return "", fmt.Errorf("knot endpoint %q is not an https url", s.ServiceEndpoint)
		}
		return u.Host, nil
	}
	return "", errors.New("did document names no knot")
}
