package web

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/ipc"
	"github.com/codelif/pi-router/internal/smb"
	"github.com/codelif/pi-router/internal/vpscache"
)

// Browser serves the public file browser.
//
// This is the part of the console that is not for the operator. It answers
// without a session, it is the first thing at the router's hostname, and most
// of the people using it will never know the dashboard exists. Two consequences
// run through everything below: it is read-only, and it assumes every request
// is hostile until the path in it has been proved to name something inside a
// configured share.
type Browser struct {
	cfg     config.FileserverConfig
	backend smb.Backend
	client  *ipc.Client
	log     *slog.Logger

	sources sourceClassifier

	sessions     *browseSessions
	cache        *listingCache
	rate         *browseRate
	manifestRate *manifestRate
	transfers    *transferLimits
	usage        *usageMeter
	checksums    chan struct{}
	versions     *versionStore
	signer       *vpscache.CapabilitySigner

	manifestMu      sync.Mutex
	manifestFlights map[string]*manifestFlight

	requestTimeout time.Duration

	// account holds the credential router-authenticated hosts browse with. It
	// is fetched from the daemon rather than read from disk, because this
	// process has no key to decrypt anything with.
	accountMu sync.RWMutex
	account   smb.Credential
	// accountFetched guards against re-fetching on every request when the
	// daemon has nothing to give.
	accountFetched time.Time
}

// NewBrowser builds the file browser from configuration.
func NewBrowser(cfg *config.Config, client *ipc.Client, log *slog.Logger) (*Browser, error) {
	fileserver := cfg.Fileserver
	limits := fileserver.Limits
	checksumConcurrent := limits.ChecksumConcurrent
	if checksumConcurrent <= 0 {
		checksumConcurrent = 2
	}
	versionRecords := limits.VersionRecords
	if versionRecords <= 0 {
		versionRecords = 512
	}

	var backend smb.Backend
	switch fileserver.Driver {
	case config.FileserverDriverMemory:
		backend = smb.NewMemory()
	default:
		backend = smb.NewClient(smb.ClientOptions{
			DialTimeout: limits.DialTimeout.Or(10 * time.Second),
			IdleTimeout: 2 * time.Minute,
			MaxSessions: limits.MaxSessions,
			Logger:      log,
		})
	}
	signingKey := signingKeyPath(fileserver.SigningKey, "/etc/pi-router/chunk_signing_key.pem")
	if signingKey == "" && fileserver.Driver != config.FileserverDriverMemory {
		return nil, errors.New("fileserver requires a persistent chunk signing key")
	}
	signer, err := vpscache.NewCapabilitySigner(signingKey)
	if err != nil {
		return nil, err
	}

	return &Browser{
		cfg:             fileserver,
		backend:         backend,
		client:          client,
		log:             log,
		sources:         newSourceClassifier(cfg),
		sessions:        newBrowseSessions(limits.SessionIdle.Duration, limits.SessionMax.Duration, 256),
		cache:           newListingCache(limits.ListCacheTTL.Duration, 512),
		rate:            newBrowseRate(limits.ListRequestsPerMinute, 2*time.Second),
		manifestRate:    newManifestRate(30),
		transfers:       newTransferLimits(limits.MaxConcurrent, limits.PerSourceDownloads),
		usage:           newUsageMeter(client, limits.DailyBudget.Bytes),
		checksums:       make(chan struct{}, checksumConcurrent),
		versions:        newVersionStore(versionRecords, maxVersionBytes),
		signer:          signer,
		manifestFlights: make(map[string]*manifestFlight),
		requestTimeout:  limits.RequestTimeout.Or(30 * time.Second),
	}, nil
}

func signingKeyPath(configured, fallback string) string {
	if configured != "" {
		return configured
	}
	if info, err := os.Stat(fallback); err == nil && info.Mode().IsRegular() {
		return fallback
	}
	return ""
}

// Run keeps the browser's background work going until the context ends:
// expiring credential sessions, closing idle connections, and writing down
// what has been served.
func (b *Browser) Run(ctx context.Context) {
	// Seed the day's relayed total so a console restart does not hand the
	// budget a second allowance.
	b.flushUsage(ctx)

	housekeeping := time.NewTicker(30 * time.Second)
	defer housekeeping.Stop()

	for {
		select {
		case <-ctx.Done():
			// One last flush, on a fresh context: the one that just ended
			// cannot carry a call.
			final, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			b.flushUsage(final)
			cancel()
			b.backend.Close()
			return
		case now := <-housekeeping.C:
			b.sessions.Sweep()
			if client, ok := b.backend.(*smb.Client); ok {
				client.Reap(now)
			}
			b.flushUsage(ctx)
		}
	}
}

func (b *Browser) flushUsage(ctx context.Context) {
	if err := b.usage.Flush(ctx); err != nil {
		b.log.Debug("recording file browser usage", "error", err)
	}
}

// --- handlers ---------------------------------------------------------------

// handleBrowseHosts returns the host list and which of them need credentials.
//
// The list is closed and comes from configuration alone. Nothing anywhere
// accepts an address, because a file browser that does is an open proxy into
// whatever the router can reach.
func (b *Browser) handleBrowseHosts(w http.ResponseWriter, r *http.Request) {
	type hostView struct {
		ID       string `json:"id"`
		Label    string `json:"label"`
		NeedsYou bool   `json:"needs_credentials"`
		SignedIn bool   `json:"signed_in"`
	}

	token := browseToken(r)
	hosts := make([]hostView, 0, len(b.cfg.Hosts))
	for _, host := range b.cfg.Hosts {
		view := hostView{
			ID:       host.ID,
			Label:    host.Label,
			NeedsYou: host.Auth == config.FileserverAuthUser,
			// A host the router browses for everyone is always ready; one that
			// wants the visitor's own credentials is ready once they have
			// given them.
			SignedIn: true,
		}
		if view.NeedsYou {
			_, view.SignedIn = b.sessions.Lookup(token, host.ID)
		}
		hosts = append(hosts, view)
	}

	used, budget := b.usage.Remaining()
	writeJSON(w, http.StatusOK, map[string]any{
		"hosts":   hosts,
		"default": b.cfg.Default,
		// Shown to a visitor when a download is refused, so "try again later"
		// has a number attached to it rather than being a shrug.
		"budget": map[string]any{
			"used":    used,
			"total":   budget,
			"relayed": b.relayed(r),
		},
	})
}

// handleBrowseList reads one directory.
func (b *Browser) handleBrowseList(w http.ResponseWriter, r *http.Request) {
	host, cred, ok := b.resolve(w, r)
	if !ok {
		return
	}

	path, err := smb.ParsePath(r.URL.Query().Get("path"))
	if err != nil {
		writeBrowseError(w, err)
		return
	}

	// "Show every share": drop the featured list and let the root fall through
	// to asking the server. Clearing the field rather than threading a flag
	// down keeps the backend interface as it was — a host either features some
	// shares or it does not, and this request has decided it does not.
	all := r.URL.Query().Has("all")
	if all {
		host.Featured = nil
	}

	if delay := b.rate.Delay(b.source(r)); delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}

	// The two answers to the same path are different documents, so they need
	// different cache entries and different ETags. Sharing either would serve
	// three shares to a visitor who asked for all 218, or the reverse.
	key := host.ID + "\x00" + cred.Fingerprint() + "\x00" + path.String()
	if all {
		key += "\x00all"
	}
	if response, hit := b.cache.Get(key); hit {
		b.writeListing(w, r, response)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), b.requestTimeout)
	defer cancel()

	listing, err := b.backend.List(ctx, host, cred, path)
	if err != nil {
		b.noteAuthFailure(ctx, host, err)
		writeBrowseError(w, err)
		return
	}

	body, err := json.Marshal(map[string]any{
		"host":      host.ID,
		"path":      path.String(),
		"entries":   listing.Entries,
		"truncated": listing.Truncated,
		// Set only at a root answered from a featured list: the server has more
		// shares than these, and the page may offer to fetch them.
		"more": listing.More,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not render that listing")
		return
	}

	response := b.cache.Put(key, body, host.Auth == smb.AuthRouter)
	// One listing request, whichever path it came in on. Bytes are counted
	// separately for downloads, which are the ones that matter.
	b.usage.Record(host.ID, b.relayed(r), 0, 1)
	b.writeListing(w, r, response)
}

// writeListing sends a listing, or a 304 when the browser already has it.
//
// The revalidation is worth the header round trip: a directory listing is
// small but a visitor walking a tree re-requests the same handful of them
// constantly, and an empty 304 is a fraction of the bytes of the smallest
// listing that could replace it.
func (b *Browser) writeListing(w http.ResponseWriter, r *http.Request, response listingResponse) {
	header := w.Header()
	// Overrides the blanket no-store: that directive tells a browser not to
	// keep the response at all, which would make the representation ETag unusable.
	// "no-cache" keeps it and requires revalidation, which is what allows the
	// 304 this whole path exists for.
	cacheScope := "private"
	if response.public {
		cacheScope = "public"
	}
	header.Set("Cache-Control", cacheScope+", no-cache")
	addVary(header, "Cookie")

	available := map[string]bool{"identity": true}
	if response.public {
		identityLength := len(response.representations["identity"].body)
		for _, encoding := range []string{"br", "gzip"} {
			if representation, ok := response.representations[encoding]; ok && len(representation.body) < identityLength {
				available[encoding] = true
			}
		}
		addVary(header, "Accept-Encoding")
	}
	encoding, acceptable := negotiateEncoding(r.Header.Get("Accept-Encoding"), available)
	if !acceptable {
		http.Error(w, "no acceptable response encoding", http.StatusNotAcceptable)
		return
	}
	representation := response.representations[encoding]
	header.Set("ETag", representation.etag)
	if encoding != "identity" {
		header.Set("Content-Encoding", encoding)
	} else {
		header.Del("Content-Encoding")
	}

	if match := r.Header.Get("If-None-Match"); match != "" && etagMatches(match, representation.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	header.Set("Content-Type", "application/json; charset=utf-8")
	w.Write(representation.body)
}

// handleBrowseFile streams one file.
func (b *Browser) handleBrowseFile(w http.ResponseWriter, r *http.Request) {
	host, cred, ok := b.resolve(w, r)
	if !ok {
		return
	}

	path, err := smb.ParsePath(r.URL.Query().Get("path"))
	if err != nil {
		writeBrowseError(w, err)
		return
	}
	if path.Rest == "" {
		writeError(w, http.StatusBadRequest, "invalid", "that names a share, not a file")
		return
	}

	relayed := b.relayed(r)
	if b.usage.Exhausted(relayed) {
		used, budget := b.usage.Remaining()
		writeError(w, http.StatusServiceUnavailable, "budget",
			"The file browser has served its allowance of "+formatBytes(budget)+
				" for today over the internet ("+formatBytes(used)+" used). "+
				"It resets at midnight, and downloads from the local network are unaffected.")
		return
	}

	release, reason := b.transfers.Acquire(b.source(r))
	if release == nil {
		writeError(w, http.StatusServiceUnavailable, "busy", reason)
		return
	}
	defer release()

	// The request's own context, with no deadline of its own.
	//
	// Not a timeout context: the SMB client ties the returned handle to
	// whatever context opened it, so cancelling that after Open — which is
	// what bounding this looked like — leaves a handle whose every read fails.
	// The connect and authenticate phases are bounded inside the client by
	// DialTimeout, and the transfer itself must not be bounded at all: a large
	// file over a slow link is slow on purpose, and a deadline here would cut
	// exactly the downloads this feature exists to serve.
	file, err := b.backend.Open(r.Context(), host, cred, path)
	if err != nil {
		b.noteAuthFailure(r.Context(), host, err)
		writeBrowseError(w, err)
		return
	}
	defer file.Close()

	name := path.Rest
	if index := strings.LastIndex(name, "/"); index >= 0 {
		name = name[index+1:]
	}

	header := w.Header()
	header.Set("Content-Type", "application/octet-stream")
	header.Set("Content-Disposition", contentDisposition(name))
	// Sniffing is already off globally; saying so again here is cheap next to
	// serving arbitrary campus files to a browser.
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "private, no-store")
	// Range is what turns an interrupted download of a 350 MB lecture into a
	// resumption rather than a restart. http.ServeContent implements it, and
	// advertising it here lets a client know before it tries.
	header.Set("Accept-Ranges", "bytes")

	counter := &countingWriter{
		inner: w,
		report: func(bytes int64) {
			b.usage.Record(host.ID, relayed, bytes, 0)
		},
	}
	b.usage.Record(host.ID, relayed, 0, 1)
	defer counter.Done()

	http.ServeContent(&countingResponseWriter{ResponseWriter: w, counter: counter},
		r, name, file.ModTime(), file)
}

// handleBrowseSignIn proves a visitor's own credentials and holds them.
func (b *Browser) handleBrowseSignIn(w http.ResponseWriter, r *http.Request) {
	if !checkRequestOrigin(r) {
		writeError(w, http.StatusForbidden, "forbidden", "cross-origin request rejected")
		return
	}
	var params struct {
		Host     string `json:"host"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decode(w, r, &params) {
		return
	}

	host, ok := b.cfg.Host(params.Host)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown_host", "there is no such host")
		return
	}
	if host.Auth != config.FileserverAuthUser {
		writeError(w, http.StatusBadRequest, "invalid",
			"that host does not take your credentials")
		return
	}
	if params.Username == "" || params.Password == "" {
		writeError(w, http.StatusBadRequest, "invalid",
			"a username and password are both required")
		return
	}

	// Signing in is a login, and it is unauthenticated, so it is rate limited
	// the same way a listing is — by delay, not refusal.
	if delay := b.rate.Delay(b.source(r)); delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}

	cred := smb.Credential{Username: params.Username, Password: params.Password}
	if user, domain, found := strings.Cut(params.Username, `\`); found {
		cred.Domain, cred.Username = user, domain
	}

	// Prove them before holding them, so a typo is reported now rather than
	// on the visitor's next click.
	ctx, cancel := context.WithTimeout(r.Context(), b.requestTimeout)
	defer cancel()
	if _, err := b.backend.List(ctx, b.toSMBHost(host), cred, smb.Path{}); err != nil {
		writeBrowseError(w, err)
		return
	}

	token, err := b.sessions.Create(host.ID, cred)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not start a session")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     browseCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
		// No Expires: the cookie dies with the browser session, which matches
		// where the credential it points at lives.
	})
	writeJSON(w, http.StatusOK, map[string]any{"host": host.ID, "username": cred.Username})
}

// handleBrowseSignOut forgets a visitor's credentials immediately.
func (b *Browser) handleBrowseSignOut(w http.ResponseWriter, r *http.Request) {
	if !checkRequestOrigin(r) {
		writeError(w, http.StatusForbidden, "forbidden", "cross-origin request rejected")
		return
	}
	b.sessions.Forget(browseToken(r))
	http.SetCookie(w, &http.Cookie{
		Name:     browseCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

// --- request plumbing -------------------------------------------------------

// resolve turns a request into the host and credential it should be served
// with, or writes the reason it cannot be.
func (b *Browser) resolve(w http.ResponseWriter, r *http.Request) (smb.Host, smb.Credential, bool) {
	return b.resolveID(w, r, r.URL.Query().Get("host"))
}

func (b *Browser) resolveID(w http.ResponseWriter, r *http.Request, id string) (smb.Host, smb.Credential, bool) {
	if id == "" {
		id = b.cfg.Default
	}
	configured, ok := b.cfg.Host(id)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown_host", "there is no such host")
		return smb.Host{}, smb.Credential{}, false
	}
	host := b.toSMBHost(configured)

	if configured.Auth == config.FileserverAuthUser {
		cred, signedIn := b.sessions.Lookup(browseToken(r), configured.ID)
		if !signedIn {
			writeError(w, http.StatusUnauthorized, "needs_credentials",
				"Sign in with your own "+configured.Label+" credentials to browse this host.")
			return smb.Host{}, smb.Credential{}, false
		}
		return host, cred, true
	}

	cred, err := b.routerAccount(r.Context())
	if err != nil {
		writeBrowseError(w, err)
		return smb.Host{}, smb.Credential{}, false
	}
	return host, cred, true
}

func (b *Browser) toSMBHost(host config.FileserverHost) smb.Host {
	return smb.Host{
		ID:               host.ID,
		Label:            host.Label,
		Address:          host.Address,
		Auth:             smb.AuthMode(host.Auth),
		Shares:           host.Shares,
		Featured:         host.FeaturedShares,
		Personal:         host.Personal(),
		PersonalPrefixes: host.PersonalPrefixes,
	}
}

// routerAccount returns the credential the anonymous hosts browse with,
// fetching it from the daemon on first use.
func (b *Browser) routerAccount(ctx context.Context) (smb.Credential, error) {
	b.accountMu.RLock()
	cred := b.account
	b.accountMu.RUnlock()
	if !cred.Empty() {
		return cred, nil
	}
	return b.fetchAccount(ctx)
}

func (b *Browser) fetchAccount(ctx context.Context) (smb.Credential, error) {
	b.accountMu.Lock()
	defer b.accountMu.Unlock()

	// Another request may have fetched it while this one waited.
	if !b.account.Empty() && time.Since(b.accountFetched) < time.Minute {
		return b.account, nil
	}
	// Do not hammer the daemon when it has nothing to give: a misconfigured
	// account would otherwise mean one IPC round trip per page view.
	if b.account.Empty() && !b.accountFetched.IsZero() &&
		time.Since(b.accountFetched) < 30*time.Second {
		return smb.Credential{}, &smb.Error{
			Code:    smb.CodeAuthFailed,
			Message: "The file browser has no account configured to read with.",
		}
	}

	fetchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var result struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	b.accountFetched = time.Now()
	if err := b.client.Call(fetchCtx, ipc.MethodFileserverAccount, nil, &result); err != nil {
		var coded *ipc.Error
		message := "The file browser has no account configured to read with."
		if errors.As(err, &coded) && coded.Code == ipc.CodeNotFound {
			message = "The file browser's account is not configured on this router."
		}
		// The error is logged, not returned: it names configuration a visitor
		// has no business seeing, and cannot act on either way.
		b.log.Error("fetching the file browser account", "error", err)
		return smb.Credential{}, &smb.Error{Code: smb.CodeAuthFailed, Message: message}
	}

	b.account = smb.Credential{Username: result.Username, Password: result.Password}
	return b.account, nil
}

// noteAuthFailure drops a cached router account the file server has rejected,
// so the next request picks up a password the operator has since rotated
// rather than failing until the console is restarted.
func (b *Browser) noteAuthFailure(ctx context.Context, host smb.Host, err error) {
	if host.Auth != smb.AuthRouter || !smb.AuthFailed(err) {
		return
	}
	b.accountMu.Lock()
	b.account = smb.Credential{}
	b.accountMu.Unlock()
}

func (b *Browser) relayed(r *http.Request) bool {
	return b.sources.relayed(r)
}

func (b *Browser) source(r *http.Request) string {
	return b.sources.address(r)
}

// handleFileserverStatus reports the browser's state to the operator.
//
// Authenticated, unlike everything else in this file: this is dashboard
// information, and the people using the file browser have no business seeing
// how much of the day's allowance is left or how many others are signed in.
//
// It merges two sources because they know different halves. The daemon holds
// the day-by-day record that survives restarts; this process holds what is
// happening right now — live credential sessions and transfers in flight —
// which was never written down anywhere.
func (b *Browser) handleFileserverStatus(w http.ResponseWriter, r *http.Request, _ session) {
	var recorded json.RawMessage
	err := b.client.Call(r.Context(), ipc.MethodFileserverStatus,
		map[string]int{"limit": 60}, &recorded)
	if err != nil {
		writeIPCError(w, err)
		return
	}

	payload := map[string]any{}
	if unmarshalErr := json.Unmarshal(recorded, &payload); unmarshalErr != nil {
		writeError(w, http.StatusBadGateway, "unavailable",
			"the router daemon returned something unreadable")
		return
	}

	used, budget := b.usage.Remaining()
	// The in-memory counter is ahead of the record between flushes, so prefer
	// it: an operator watching a large download should see it climbing, not
	// jump every thirty seconds.
	payload["relayed_today"] = used
	payload["daily_budget"] = budget
	payload["hosts"] = b.hostViews()
	payload["sessions"] = b.sessions.Count()
	payload["transfers"] = b.transfers.InFlight()

	writeJSON(w, http.StatusOK, payload)
}

func (b *Browser) hostViews() []map[string]any {
	views := make([]map[string]any, 0, len(b.cfg.Hosts))
	for _, host := range b.cfg.Hosts {
		views = append(views, map[string]any{
			"id":                host.ID,
			"label":             host.Label,
			"address":           host.Address,
			"needs_credentials": host.Auth == config.FileserverAuthUser,
		})
	}
	return views
}

// --- helpers ---------------------------------------------------------------

func browseToken(r *http.Request) string {
	cookie, err := r.Cookie(browseCookie)
	if err != nil {
		return ""
	}
	return cookie.Value
}

// writeBrowseError maps an SMB failure onto a status and a coded body.
//
// The codes reach the interface and decide what it does: a denial marks the
// folder and stays marked, a rejection reopens the sign-in dialog, and
// everything else is a message. That is why they are distinguished at all.
func writeBrowseError(w http.ResponseWriter, err error) {
	code := smb.Code(err)
	status := http.StatusBadGateway
	switch code {
	case smb.CodeDenied:
		status = http.StatusForbidden
	case smb.CodeAuthFailed:
		status = http.StatusUnauthorized
	case smb.CodeNotFound, smb.CodeNoSuchShare:
		status = http.StatusNotFound
	case smb.CodeInvalidPath, smb.CodeUnknownHost:
		status = http.StatusBadRequest
	case smb.CodeBusy:
		status = http.StatusServiceUnavailable
	case smb.CodeUnreachable:
		status = http.StatusBadGateway
	case smb.CodeInternal:
		status = http.StatusBadGateway
	}
	writeError(w, status, code, smb.Message(err))
}

// etagMatches implements the If-None-Match comparison, including the
// comma-separated list and the wildcard.
func etagMatches(header, etag string) bool {
	header = strings.TrimSpace(header)
	if header == "*" {
		return true
	}
	for candidate := range strings.SplitSeq(header, ",") {
		candidate = strings.TrimSpace(candidate)
		candidate = strings.TrimPrefix(candidate, "W/")
		if candidate == etag {
			return true
		}
	}
	return false
}

// contentDisposition builds a header that survives a name the router did not
// choose.
//
// Names on a campus file server contain spaces, quotes, commas, and every
// alphabet in use on it. The ASCII form is sanitised so it cannot break out of
// the quoted string, and the RFC 5987 form carries the real name for every
// browser made in the last decade.
func contentDisposition(name string) string {
	ascii := make([]rune, 0, len(name))
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f:
			// dropped: a control character here can forge a header
		case r > 0x7e:
			ascii = append(ascii, '_')
		case r == '"' || r == '\\':
			ascii = append(ascii, '_')
		default:
			ascii = append(ascii, r)
		}
	}
	fallback := strings.TrimSpace(string(ascii))
	if fallback == "" {
		fallback = "download"
	}
	return `attachment; filename="` + fallback + `"; filename*=UTF-8''` +
		url.PathEscape(name)
}

// countingResponseWriter routes ServeContent's body through the byte counter
// while leaving header and status handling to the real writer.
type countingResponseWriter struct {
	http.ResponseWriter
	counter *countingWriter
}

func (w *countingResponseWriter) Write(p []byte) (int, error) {
	return w.counter.Write(p)
}

// formatBytes renders a size the way the rest of the console does: decimal
// units, because every quota this router is measured against is quoted in them.
func formatBytes(value int64) string {
	if value <= 0 {
		return "0 B"
	}
	units := []string{"B", "kB", "MB", "GB", "TB"}
	scaled := float64(value)
	index := 0
	for scaled >= 1000 && index < len(units)-1 {
		scaled /= 1000
		index++
	}
	if scaled < 10 && index > 0 {
		return strings.TrimSuffix(formatFloat(scaled, 1), ".0") + " " + units[index]
	}
	return formatFloat(scaled, 0) + " " + units[index]
}

func formatFloat(value float64, places int) string {
	body, err := json.Marshal(roundTo(value, places))
	if err != nil {
		return "0"
	}
	return string(body)
}

func roundTo(value float64, places int) float64 {
	factor := 1.0
	for range places {
		factor *= 10
	}
	return float64(int64(value*factor+0.5)) / factor
}
