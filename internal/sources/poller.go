// Package sources polls external ICS feeds and folds their events into the
// per-user calendar model. One sweep runs on a ticker; each feed is polled
// when its own interval has elapsed, with ETag and If-Modified-Since to avoid
// refetching unchanged feeds.
package sources

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"

	goical "github.com/emersion/go-ical"

	"github.com/furryfoxcorp/calshare/internal/ical"
	"github.com/furryfoxcorp/calshare/internal/secret"
	"github.com/furryfoxcorp/calshare/internal/storage"
)

// Poller fetches ICS feeds and syncs their events into storage.
type Poller struct {
	db              *storage.DB
	client          *http.Client
	logger          *slog.Logger
	defaultInterval time.Duration
	dataKey         []byte // decrypts stored feed credentials

	// blockIP reports whether a resolved feed IP must be refused (SSRF guard).
	// nil means all destinations are allowed (self-hosters serving LAN feeds).
	blockIP func(net.IP) bool
}

// New builds a poller. defaultInterval is used for feeds with no explicit
// interval. dataKey decrypts upstream Basic-auth passwords; it may be nil when
// no feed uses credentials.
//
// By default the poller refuses to fetch feeds whose URL resolves to a private
// or otherwise non-global-unicast address (loopback, link-local incl. the cloud
// metadata endpoint, RFC1918/ULA, unspecified, multicast). This is an SSRF
// guard: an authenticated user could otherwise point a feed at an internal
// service. Self-hosters who legitimately serve feeds on a LAN can opt out by
// setting CALDAV_ALLOW_PRIVATE_SOURCES to a truthy value.
func New(db *storage.DB, defaultInterval time.Duration, dataKey []byte, logger *slog.Logger) *Poller {
	p := &Poller{
		db:              db,
		logger:          logger,
		defaultInterval: defaultInterval,
		dataKey:         dataKey,
	}
	if !allowPrivateSources() {
		p.blockIP = isBlockedIP
	}
	p.client = p.newClient()
	return p
}

// allowPrivateSources reports whether the SSRF guard is disabled. Default is
// secure (guard on); only an explicit truthy env var turns it off.
func allowPrivateSources() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CALDAV_ALLOW_PRIVATE_SOURCES"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// newClient builds the fetch client. The SSRF guard is enforced at two layers:
//   - a dialer Control hook re-checks the concrete resolved IP on every dial,
//     including each redirect hop, which also defeats DNS rebinding (the check
//     runs on the actual address being connected to, not a name resolved
//     earlier); and
//   - CheckRedirect refuses a redirect whose target host resolves to a blocked
//     address before the hop is even attempted.
func (p *Poller) newClient() *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	dialer.Control = func(_, address string, _ syscall.RawConn) error {
		return p.checkDialAddr(address)
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: transport}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		return p.checkHostAllowed(req.URL)
	}
	return client
}

// checkDialAddr blocks a dial to a resolved "ip:port" if the IP is private or
// otherwise non-global. address here is post-DNS-resolution, so this is the
// authoritative check.
func (p *Poller) checkDialAddr(address string) error {
	if p.blockIP == nil {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("refusing to dial non-IP address %q", host)
	}
	if p.blockIP(ip) {
		return fmt.Errorf("refusing to fetch feed from blocked address %s", ip)
	}
	return nil
}

// checkHostAllowed resolves u's host and refuses it if any resolved address is
// blocked. Used as a pre-flight for redirect targets.
func (p *Poller) checkHostAllowed(u *url.URL) error {
	if p.blockIP == nil || u == nil {
		return nil
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		if p.blockIP(ip) {
			return fmt.Errorf("refusing to fetch feed from blocked address %s", ip)
		}
		return nil
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return err
	}
	for _, ip := range ips {
		if p.blockIP(ip) {
			return fmt.Errorf("refusing to fetch feed from blocked address %s (%s)", host, ip)
		}
	}
	return nil
}

// isBlockedIP reports whether an IP must not be fetched: loopback, link-local
// (incl. 169.254.169.254 cloud metadata), unique-local/RFC1918 private,
// unspecified, multicast, or anything else that is not a global unicast
// address.
func isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if ip.IsPrivate() { // RFC1918 IPv4 and RFC4193 ULA IPv6
		return true
	}
	return !ip.IsGlobalUnicast()
}

// Run sweeps due feeds every minute until ctx is cancelled. It waits a short
// random moment first so a fleet of feeds does not all fire at startup.
func (p *Poller) Run(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(startupJitter()):
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	p.sweep(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.sweep(ctx)
		}
	}
}

func (p *Poller) sweep(ctx context.Context) {
	cals, err := p.db.ICSCalendars(ctx)
	if err != nil {
		p.logger.Error("ics sweep: list calendars", "err", err)
		return
	}
	now := time.Now().UTC()
	for i := range cals {
		c := cals[i]
		if !p.due(&c, now) {
			continue
		}
		if err := p.PollOnce(ctx, &c); err != nil {
			p.logger.Warn("ics poll failed", "calendar_id", c.ID, "url", c.ICSURL, "err", err)
		}
	}
}

// maxBackoff caps the failure backoff interval.
const maxBackoff = 24 * time.Hour

func (p *Poller) due(c *storage.Calendar, now time.Time) bool {
	if c.ICSURL == "" {
		return false
	}
	if c.ICSLastPolledAt == nil {
		return true
	}
	return now.Sub(*c.ICSLastPolledAt) >= p.interval(c)
}

// interval returns the effective wait before the next poll: the base interval,
// stretched by exponential backoff after consecutive failures.
func (p *Poller) interval(c *storage.Calendar) time.Duration {
	base := p.defaultInterval
	if c.ICSPollInterval > 0 {
		base = time.Duration(c.ICSPollInterval) * time.Second
	}
	if c.ICSFailCount <= 0 {
		return base
	}
	shift := c.ICSFailCount
	if shift > 20 {
		shift = 20 // avoid overflow; already far past maxBackoff
	}
	backoff := base << uint(shift)
	if backoff <= 0 || backoff > maxBackoff {
		return maxBackoff
	}
	return backoff
}

// PollOnce fetches one feed and syncs it. It records poll state regardless of
// outcome and never deletes existing events on a transport error.
func (p *Poller) PollOnce(ctx context.Context, c *storage.Calendar) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, NormalizeFeedURL(c.ICSURL), nil)
	if err != nil {
		return err
	}
	if c.ICSETag != "" {
		req.Header.Set("If-None-Match", c.ICSETag)
	}
	if c.ICSLastModified != "" {
		req.Header.Set("If-Modified-Since", c.ICSLastModified)
	}
	if c.ICSBasicUser != "" {
		pass := ""
		if len(c.ICSBasicPassEnc) > 0 && len(p.dataKey) == 32 {
			if dec, err := secret.Decrypt(p.dataKey, c.ICSBasicPassEnc); err == nil {
				pass = string(dec)
			}
		}
		req.SetBasicAuth(c.ICSBasicUser, pass)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		_ = p.db.UpdateICSPollState(ctx, c.ID, c.ICSETag, c.ICSLastModified, "unreachable", err.Error(), c.ICSFailCount+1)
		return err
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusNotModified:
		return p.db.UpdateICSPollState(ctx, c.ID, c.ICSETag, c.ICSLastModified, "not_modified", "", 0)
	case resp.StatusCode >= 400:
		_ = p.db.UpdateICSPollState(ctx, c.ID, c.ICSETag, c.ICSLastModified, "http_error", resp.Status, c.ICSFailCount+1)
		return fmt.Errorf("feed returned %s", resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 25<<20))
	if err != nil {
		_ = p.db.UpdateICSPollState(ctx, c.ID, c.ICSETag, c.ICSLastModified, "unreachable", err.Error(), c.ICSFailCount+1)
		return err
	}
	if err := p.sync(ctx, c, body); err != nil {
		_ = p.db.UpdateICSPollState(ctx, c.ID, c.ICSETag, c.ICSLastModified, "parse_error", err.Error(), c.ICSFailCount+1)
		return err
	}
	return p.db.UpdateICSPollState(ctx, c.ID, resp.Header.Get("ETag"), resp.Header.Get("Last-Modified"), "ok", "", 0)
}

// sync diffs the feed's events against stored objects: upsert each VEVENT UID,
// delete objects no longer present.
func (p *Poller) sync(ctx context.Context, c *storage.Calendar, body []byte) error {
	feed, err := ical.Decode(body)
	if err != nil {
		return err
	}

	// Group VEVENT components by UID (master plus RECURRENCE-ID overrides).
	byUID := map[string][]*goical.Component{}
	for _, child := range feed.Children {
		if child.Name != ical.CompEvent {
			continue
		}
		uid := ""
		if p := child.Props.Get("UID"); p != nil {
			uid = p.Value
		}
		if uid == "" {
			continue
		}
		byUID[uid] = append(byUID[uid], child)
	}

	// A feed that parses to zero events is treated as suspicious (a transient
	// empty-but-200 response): import nothing and, crucially, delete nothing,
	// so a glitch upstream cannot wipe the mirrored calendar.
	if len(byUID) == 0 {
		return nil
	}

	uids := make([]string, 0, len(byUID))
	for uid := range byUID {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	hrefs := uniqueHrefs(uids)

	seen := map[string]bool{}
	for _, uid := range uids {
		href := hrefs[uid]
		seen[href] = true
		comps := byUID[uid]

		cal := goical.NewCalendar()
		cal.Props.SetText("VERSION", "2.0")
		cal.Props.SetText("PRODID", "-//furryfoxcorp//calshare//EN")
		cal.Children = append(cal.Children, comps...)
		if err := ical.BundleTimezones(cal); err != nil {
			return err
		}
		blob, err := ical.Emit(cal)
		if err != nil {
			continue
		}
		if _, err := p.db.PutObject(ctx, c.ID, href, blob); err != nil {
			// Skip a single bad object rather than failing the whole feed.
			p.logger.Warn("ics sync: store object", "calendar_id", c.ID, "uid", uid, "err", err)
		}
	}

	existing, err := p.db.ListObjects(ctx, c.ID)
	if err != nil {
		return err
	}
	for i := range existing {
		if !seen[existing[i].Href] {
			_ = p.db.DeleteObject(ctx, c.ID, existing[i].Href)
		}
	}
	return nil
}

// uniqueHrefs maps each UID to a distinct object href. sanitizeHref collapses
// punctuation, so two UIDs can sanitize to the same href — without
// disambiguation one event would silently overwrite the other, with a random
// winner per poll because map iteration order is random. Colliding UIDs get a
// deterministic short-hash suffix (computed over sorted input) so the mapping
// is stable across polls.
func uniqueHrefs(uids []string) map[string]string {
	counts := make(map[string]int, len(uids))
	for _, uid := range uids {
		counts[sanitizeHref(uid)]++
	}
	out := make(map[string]string, len(uids))
	for _, uid := range uids {
		base := sanitizeHref(uid)
		if counts[base] > 1 {
			sum := sha256.Sum256([]byte(uid))
			base += "-" + hex.EncodeToString(sum[:4])
		}
		out[uid] = base + ".ics"
	}
	return out
}

// NormalizeFeedURL rewrites a webcal:// or webcals:// subscription URL (what
// Apple, Google, and Outlook hand out) to the https:// the HTTP client can
// actually fetch.
func NormalizeFeedURL(u string) string {
	switch {
	case strings.HasPrefix(u, "webcals://"):
		return "https://" + strings.TrimPrefix(u, "webcals://")
	case strings.HasPrefix(u, "webcal://"):
		return "https://" + strings.TrimPrefix(u, "webcal://")
	default:
		return u
	}
}

// startupJitter returns a small random delay (0 to 30 seconds) so a server
// with many feeds staggers its first sweep.
func startupJitter() time.Duration {
	return time.Duration(rand.Int63n(int64(30 * time.Second)))
}

func sanitizeHref(uid string) string {
	var b strings.Builder
	for _, r := range uid {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	s := b.String()
	if s == "" {
		return "object"
	}
	return s
}
