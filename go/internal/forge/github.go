// GitHub REST v3 pull-only client (design/02 §4.5.1). Conditional requests via
// If-None-Match (304 ⇒ ErrNotModified, 0 writes), a `since` updated-at fetch
// window, strict Link-header pagination, PR filtering (the issues listing returns
// pull requests too — only the pull_request field distinguishes them), and
// rate-limit respect (403 + Retry-After / x-ratelimit-remaining:0 / a body that
// names a secondary limit ⇒ RateLimitError, never a conflict). Outbound dials pass the §5.7 SSRF guard (internal/ssrfguard).
package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/ssrfguard"
	"github.com/GottZ/ctx/internal/store"
)

const (
	defaultAPIBase = store.ForgeDefaultAPIBase
	perPage        = 100 // §6.1 budget: max page size = fewest requests for 10k+ issues
	// bodyCap bounds one response read (defense against a hostile/huge body; a
	// 100-issue page is well under this).
	bodyCap = 32 << 20
	// requestTimeout bounds one request, from its dial to the end of the answer.
	requestTimeout = 30 * time.Second
)

// githubClient implements Forge against the GitHub REST API. token "" = unauth
// (60 req/h, public repos only — a private repo then 404s, surfaced as a wire
// error → backoff). The PAT is sent as a Bearer header and NEVER logged (§5.4).
type githubClient struct {
	http  *http.Client
	token string
	ids   sync.Map // the number of every repository asked for (repository), by its repoURL
	self  sync.Map // the account of the token (Author), by the API's base
}

// NewGitHubClient builds the production pull client with the SSRF-guarded
// transport. token is the resolved PAT (from the sealbox) or "" for unauth.
func NewGitHubClient(token string) Forge {
	return &githubClient{
		token: token,
		http: &http.Client{
			Timeout:   requestTimeout,
			Transport: &http.Transport{DialContext: ssrfguard.GuardedDialer().DialContext, ForceAttemptHTTP2: true},
		},
	}
}

func apiBase(repo RepoRef) string {
	if b := strings.TrimRight(repo.APIBase, "/"); b != "" {
		return b
	}
	return defaultAPIBase
}

// send issues req through a copy of c.http that follows a redirect only within
// the origin of req (checkRedirect, #459, #474), a write only to one of the
// URLs in same, the other names of what it writes (writeTargets, #509).
// net/http alone keeps the
// PAT on a redirect to the same host name on another port or to a subdomain,
// and re-sends a write's body (the issue text) on 307/308 to any host.
// GitHub's own redirects — a renamed or transferred repository answers 301
// (GET) or 307 (write) with /repositories/<id>/... — stay on the origin of the
// api_base and are followed with token and body. A refused hop returns its
// 3xx, which do and doWrite turn into an error. The rule sits here, not on
// the client NewGitHubClient builds, so it holds for every client this type
// is given.
func (c *githubClient) send(req *http.Request, same ...string) (*http.Response, error) {
	hc := *c.http
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := checkRedirect(req, via); err != nil {
			return err
		}
		if via[0].Method != http.MethodGet && !slices.ContainsFunc(same, func(target string) bool { return samePath(target, req.URL) }) {
			return redirectedWrite{&configError{fmt.Sprintf("forge: the forge redirected a %s with status %d out of the repository it was for, or to another entity; not followed (check forge.api_base, owner and repo)", via[0].Method, req.Response.StatusCode)}}
		}
		return nil
	}
	return hc.Do(req) //nolint:gosec // G704: url = base(api.github.com or PATCH-validated api_base) + owner/repo; SSRF enforced dial-time (internal/ssrfguard), every hop held to the origin of the request.
}

// checkRedirect is httpx.SameOriginRedirect without the http→https upgrade
// that rule lets through for the backend pools (#474). An api_base on http
// whose host upgrades to https has sent the token in clear text on the first
// hop already; following the upgrade hid that on every run, ended the pull
// one page later at a next-page link "on another origin", and turned a write
// answered with 301 or 302 into a GET of the target — for an issue update a
// GET of the issue, which reported success.
// The upgrade is refused before a byte of the hop is sent, and the error says
// which setting to change. A sync run no longer meets it: the run refuses a
// stored http api_base before its first request (repoRefFromForge,
// store.CheckForgeConfig, review of PR #610), and a request that starts on
// https meets no upgrade hop (httpx.SameOrigin changes the scheme only from
// http to https). The rule stays for every client this type is given, as a
// defence in depth (TestForgeRefusesSchemeUpgrade).
//
// A hop whose method differs from the first request's is refused too: net/http
// repeats a POST or PATCH answered with 301, 302 or 303 as a GET of the
// Location, without the body, and a GET of the moved issue answers 200 — the
// write "succeeded" without happening, and the push leg advanced its base.
// 307 and 308 keep method and body (GitHub's answer to a write on a renamed
// repository) and stay followed where they lead to the same entity (send).
func checkRedirect(req *http.Request, via []*http.Request) error {
	if err := httpx.SameOriginRedirect(req, via); err != nil {
		return err
	}
	if httpx.OriginOf(req.URL) != httpx.OriginOf(via[0].URL) {
		return errAPIBaseUpgrade // the one hop off the origin SameOriginRedirect follows
	}
	if req.Method != via[0].Method {
		status := 0
		if req.Response != nil {
			status = req.Response.StatusCode
		}
		return redirectedWrite{&configError{fmt.Sprintf("forge: the forge answered a %s with redirect status %d, which would repeat it as a GET without its body; not followed (check forge.api_base, owner and repo)", via[0].Method, status)}}
	}
	return nil
}

// configError is a forge error whose text says what the operator has to
// change. It is fixed text and at most a status code — never a URL, a token
// or text the remote chose — so sanitizeErr hands it to last_error as it is,
// where the operator reads it (§5.4 holds: nothing in it is token material).
type configError struct{ msg string }

func (e *configError) Error() string { return e.msg }

var (
	errAPIBaseUpgrade error = &configError{"forge: the host of forge.api_base redirects http to https, which the forge client does not follow: set forge.api_base to its https URL (this request went out over plain http)"}
	errNextIsSelf     error = &configError{"forge: the next-page link names the page that carries it; the pull stopped there"}
	errNextOffOrigin  error = &configError{"forge: the next-page link leaves the origin of the api_base; pagination stopped (set forge.api_base to the https origin the forge names in its links)"}
)

// errRedirectNotFollowed is the answer of a redirect send did not follow: its
// Location leaves the origin of the request (or it has none). The status is
// named; the Location is not — it is the remote's choice and the URL/token
// never enter an error surface (§5.4).
func errRedirectNotFollowed(status int) error {
	return &configError{fmt.Sprintf("forge: redirect status %d not followed: the forge client follows a redirect only within the origin of the api_base", status)}
}

// redirectedWrite is the error of a write the forge answered with a redirect
// that is not followed because it would not be that write any more
// (checkRedirect): GitHub's answer for an issue that was transferred.
type redirectedWrite struct{ *configError }

func (e redirectedWrite) Unwrap() error { return e.configError }

// withoutURL is err as an error of the forge client: net/http's *url.Error
// names the request URL — owner, repository, the since window, on a next page
// the query the forge chose — and the URL never enters an error surface
// (§5.4). The text below it is not safe either: a redirect whose Location
// does not parse quotes the whole Location, a broken status line the bytes
// the remote sent. So the error names its class only (transportFailure),
// and keeps the cause for errors.Is and errors.As. A configError (a refused
// hop, which checkRedirect returns through it) comes back as itself.
func withoutURL(what string, err error) error {
	var rw redirectedWrite
	if errors.As(err, &rw) {
		return rw
	}
	var ce *configError
	if errors.As(err, &ce) {
		return ce
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Op == "parse" {
			return &transportFailure{what: what, class: "the URL does not parse", err: ue.Err}
		}
		err = ue.Err
	}
	return &transportFailure{what: what, class: failureClass(err), err: err}
}

// transportFailure is a failed request of the forge client: its text is what
// failed and a class, its cause stays reachable through Unwrap.
type transportFailure struct {
	what, class string
	err         error
}

func (e *transportFailure) Error() string { return e.what + ": " + e.class }
func (e *transportFailure) Unwrap() error { return e.err }

// failureClass names a transport failure without the text the remote chose:
// a cancel, a timeout, or a network error as net.OpError writes it — the
// operation and the address dialed (the api_base host, or the SSRF guard's
// refusal of it), never a path or a query.
func failureClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	}
	var op *net.OpError
	if errors.As(err, &op) {
		return op.Error()
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timed out"
	}
	return "transport error"
}

// do issues one GET with conditional/auth headers and maps the transport-level
// forge semantics (304, rate limit) onto errors. On a normal 2xx it returns the
// response for the caller to decode. The caller MUST close resp.Body.
func (c *githubClient) do(ctx context.Context, url, etag string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil) //nolint:gosec // G107: url is base(api.github.com or a PATCH-validated api_base) + owner/repo; SSRF is enforced dial-time by the §5.7 guard (internal/ssrfguard), not on this string.
	if err != nil {
		return nil, withoutURL("forge: build request", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := c.send(req)
	if err != nil {
		// Never wrap the URL/token into the error surface (leak-scan line, §5.4).
		return nil, withoutURL("forge: request failed", err)
	}
	switch {
	case resp.StatusCode == http.StatusNotModified:
		_ = resp.Body.Close()
		return nil, ErrNotModified
	case isRateLimited(resp):
		rl := rateLimitFrom(resp)
		_ = resp.Body.Close()
		return nil, rl
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		_ = resp.Body.Close()
		return nil, errRedirectNotFollowed(resp.StatusCode)
	case resp.StatusCode >= 400:
		_ = resp.Body.Close()
		return nil, statusError(resp.StatusCode)
	}
	return resp, nil
}

// statusError is an answer the client does not take: 400 and above, but for a
// rate limit.
type statusError int

func (e statusError) Error() string { return fmt.Sprintf("forge: unexpected status %d", int(e)) }

// writeStatusError is statusError of a write.
type writeStatusError int

func (e writeStatusError) Error() string {
	return fmt.Sprintf("forge: unexpected write status %d", int(e))
}

// writeRefused says whether err is the forge's refusal of a write, as against a
// forge that failed, was not reached or limits the rate.
func writeRefused(err error) bool {
	var limited *RateLimitError
	var failed *transportFailure
	var asked statusError
	if errors.As(err, &limited) || errors.As(err, &failed) || errors.As(err, &asked) && asked >= 500 {
		return false // also of the question about the entity that followed it (writeEntity)
	}
	var redirected redirectedWrite
	var status writeStatusError
	return errors.As(err, &redirected) ||
		errors.As(err, &status) && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooEarly
}

// isRateLimited reports whether resp is a GitHub rate-limit rejection: a 429, or
// a 403 whose remaining budget is 0, which carries a Retry-After, or whose body
// names a secondary limit. A plain 403 (permissions) is NOT rate limiting. It
// reads the body of a 403 without either header, which nothing else reads.
func isRateLimited(resp *http.Response) bool {
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return true
	case resp.StatusCode != http.StatusForbidden:
		return false
	case resp.Header.Get("Retry-After") != "", resp.Header.Get("X-RateLimit-Remaining") == "0":
		return true
	}
	return namesSecondaryLimit(resp.Body)
}

// namesSecondaryLimit says whether the body of a 403 is that of a secondary rate
// limit. GitHub answers one with 403 or 429 "and an error message that indicates
// that you exceeded a secondary rate limit", and documents the wait for an
// answer with neither a Retry-After nor a remaining budget of 0: at least a
// minute, then exponentially longer (REST API, "Rate limits for the REST API"),
// which is expBackoff. The message has no documented wording, so the body is read
// as GitHub's own clients read it: by the documentation_url (go-github; the
// older anchor is that of the abuse limits, as an older GitHub Enterprise Server
// calls them) or by the words "secondary rate" in the message (octokit).
func namesSecondaryLimit(body io.Reader) bool {
	var said struct {
		Message string `json:"message"`
		URL     string `json:"documentation_url"`
	}
	if json.NewDecoder(io.LimitReader(body, bodyCap)).Decode(&said) != nil {
		return false
	}
	return strings.HasSuffix(said.URL, "secondary-rate-limits") || strings.HasSuffix(said.URL, "#abuse-rate-limits") ||
		strings.Contains(strings.ToLower(said.Message), "secondary rate")
}

func rateLimitFrom(resp *http.Response) *RateLimitError {
	rl := &RateLimitError{Message: "github rate limit"}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(ra)); err == nil && secs >= 0 {
			rl.RetryAfter = time.Duration(secs) * time.Second
		}
	}
	if rs := resp.Header.Get("X-RateLimit-Reset"); rs != "" {
		if epoch, err := strconv.ParseInt(strings.TrimSpace(rs), 10, 64); err == nil {
			rl.Reset = time.Unix(epoch, 0)
		}
	}
	return rl
}

// writeTargets is the URL of what path names below repo, and behind it the one
// GitHub redirects a write on a renamed or transferred repository to:
// /repositories/<number>/<path>. The number is the one the forge gave repo when
// the run asked which repository it is (RepositoryID), so a write that follows
// the redirect still lands in that repository. Every other redirect leads
// somewhere else, the issue's text with it: a forge that sent one had the edit of
// issue 5 land in another repository of the same origin, and it counted as
// pushed (issue #509). Such a write is refused as one GitHub answers with 301,
// and the push asks the repository for the entity.
func (c *githubClient) writeTargets(repo RepoRef, path string) []string {
	targets := []string{repoURL(repo) + "/" + path}
	if id, ok := c.ids.Load(repoURL(repo)); ok {
		targets = append(targets, fmt.Sprintf("%s/repositories/%d/%s", apiBase(repo), id, path))
	}
	return targets
}

// samePath says whether u, on the origin of target already, names what target
// does.
func samePath(target string, u *url.URL) bool {
	t, err := url.Parse(target)
	return err == nil && t.EscapedPath() == u.EscapedPath() && u.RawQuery == ""
}

// doWrite issues one POST/PATCH of path below repo with a JSON body + conditional/auth headers and
// maps the forge rate-limit semantics (§4.5.3) onto RateLimitError (never a
// conflict). It returns the decoded body for the caller (create needs the new
// number/id). The URL/token never enter an error surface (§5.4 leak-scan line).
func (c *githubClient) doWrite(ctx context.Context, repo RepoRef, method, path string, payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("forge: marshal write payload: %w", err)
	}
	targets := c.writeTargets(repo, path)
	req, err := http.NewRequestWithContext(ctx, method, targets[0], bytes.NewReader(body)) //nolint:gosec // G107: url = base(api.github.com or PATCH-validated api_base) + owner/repo; SSRF enforced dial-time (internal/ssrfguard).
	if err != nil {
		return nil, withoutURL("forge: build write request", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.send(req, targets...)
	if err != nil {
		return nil, withoutURL("forge: write request failed", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case isRateLimited(resp):
		return nil, rateLimitFrom(resp)
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return nil, errRedirectNotFollowed(resp.StatusCode)
	case resp.StatusCode >= 400:
		return nil, writeStatusError(resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, bodyCap))
}

// ── push (Welle I-H) ─────────────────────────────────────────────────────────.

func (c *githubClient) CreateIssue(ctx context.Context, repo RepoRef, in IssueCreate) (int64, *time.Time, error) {
	raw, err := c.doWrite(ctx, repo, http.MethodPost, "issues", in)
	if err != nil {
		return 0, nil, err
	}
	var out struct {
		Number int64 `json:"number"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return 0, nil, fmt.Errorf("forge: decode created issue: %w", err)
	}
	if out.Number <= 0 {
		return 0, nil, fmt.Errorf("forge: created issue has no number")
	}
	return out.Number, answerStamp(raw), nil
}

func (c *githubClient) UpdateIssue(ctx context.Context, repo RepoRef, number int64, p IssuePatch) (*time.Time, error) {
	issue := fmt.Sprintf("issues/%d", number)
	raw, err := c.writeEntity(ctx, repo, http.MethodPatch, issue, issue, p)
	if err != nil {
		return nil, err
	}
	return answerStamp(raw), nil
}

func (c *githubClient) CreateComment(ctx context.Context, repo RepoRef, issueNumber int64, body string) (int64, *time.Time, error) {
	issue := fmt.Sprintf("issues/%d", issueNumber)
	raw, err := c.writeEntity(ctx, repo, http.MethodPost, issue+"/comments", issue, map[string]string{"body": body})
	if err != nil {
		return 0, nil, err
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return 0, nil, fmt.Errorf("forge: decode created comment: %w", err)
	}
	if out.ID <= 0 {
		return 0, nil, fmt.Errorf("forge: created comment has no id")
	}
	return out.ID, answerStamp(raw), nil
}

func (c *githubClient) UpdateComment(ctx context.Context, repo RepoRef, commentID int64, body string) (*time.Time, error) {
	comment := fmt.Sprintf("issues/comments/%d", commentID)
	raw, err := c.writeEntity(ctx, repo, http.MethodPatch, comment, comment, map[string]string{"body": body})
	if err != nil {
		return nil, err
	}
	return answerStamp(raw), nil
}

// writeEntity sends a write that needs entity, an issue or a comment below the
// repository: a PATCH of it, or the POST of a comment below its issue. The
// answers GitHub gives for one that was deleted (404, 410) or transferred (301)
// are also those for a token that may not write and for a repository that is gone
// or renamed: only where the repository says that it does not hold the entity
// is the error leftRepository, about that entity alone.
func (c *githubClient) writeEntity(ctx context.Context, repo RepoRef, method, path, entity string, payload any) ([]byte, error) {
	raw, err := c.doWrite(ctx, repo, method, path, payload)
	var status writeStatusError
	var redirected redirectedWrite
	if gone := errors.As(err, &status) && (status == http.StatusNotFound || status == http.StatusGone); !gone && !errors.As(err, &redirected) {
		return raw, err
	}
	repository, holds, askErr := c.repositoryHolds(ctx, repo, entity)
	switch {
	case askErr != nil:
		return nil, errors.Join(err, askErr)
	case holds:
		return nil, err
	}
	return nil, &leftRepository{repository: repository, err: err}
}

// leftRepository is the error of a write of an issue or a comment that the
// repository, of the identity RepositoryID gives it, does not hold any more.
type leftRepository struct {
	repository string
	err        error
}

func (e *leftRepository) Error() string { return "forge: not in the repository any more: " + e.err.Error() }
func (e *leftRepository) Unwrap() error { return e.err }

// answerStamp reads the updated_at of a write's answer: GitHub answers a
// POST or PATCH with the issue or comment the write left, its updated_at
// included (issue #509). nil when the answer carries none, a null, or one
// that does not parse as a timestamp — the write landed all the same, so
// that is no error; the push then records the write without a stamp.
func answerStamp(raw []byte) *time.Time {
	var out struct {
		UpdatedAt json.RawMessage `json:"updated_at"`
	}
	if json.Unmarshal(raw, &out) != nil || len(out.UpdatedAt) == 0 {
		return nil
	}
	var at time.Time
	if json.Unmarshal(out.UpdatedAt, &at) != nil || at.IsZero() {
		return nil
	}
	return &at
}

// ── issues ─────────────────────────────────────────────────────────────────.

// ghIssue is the subset of the GitHub issue JSON we project. PullRequest is a
// PRESENCE marker: the field exists (non-null) IFF the item is a pull request.
type ghIssue struct {
	Number      int64          `json:"number"`
	Title       string         `json:"title"`
	Body        string         `json:"body"`
	State       string         `json:"state"`
	UpdatedAt   time.Time      `json:"updated_at"`
	CreatedAt   anyTime        `json:"created_at"`
	User        anyUser        `json:"user"`
	Labels      []ghLabel      `json:"labels"`
	Assignees   []ghUser       `json:"assignees"`
	Milestone   *ghMilestone   `json:"milestone"`
	PullRequest map[string]any `json:"pull_request"`
}

// anyTime is a time that is zero where the forge sends none that can be read: it
// makes no entry unreadable.
type anyTime struct{ time.Time }

func (t *anyTime) UnmarshalJSON(raw []byte) error {
	if json.Unmarshal(raw, &t.Time) != nil {
		t.Time = time.Time{}
	}
	return nil
}

// anyUser is the id of an account, 0 where the forge sends none that can be read.
type anyUser int64

func (u *anyUser) UnmarshalJSON(raw []byte) error {
	var user struct {
		ID int64 `json:"id"`
	}
	if json.Unmarshal(raw, &user) != nil {
		user.ID = 0
	}
	*u = anyUser(user.ID)
	return nil
}

type ghLabel struct {
	Name string `json:"name"`
}
type ghUser struct {
	Login string `json:"login"`
}
type ghMilestone struct {
	Title string `json:"title"`
}

func (c *githubClient) ListIssuesSince(ctx context.Context, repo RepoRef, since time.Time, etag string) (IssuePage, error) {
	url := fmt.Sprintf("%s/repos/%s/%s/issues?state=all&sort=updated&direction=asc&per_page=%d",
		apiBase(repo), repo.Owner, repo.Repo, perPage)
	if !since.IsZero() {
		url += "&since=" + since.UTC().Format(time.RFC3339)
	}
	return c.fetchIssues(ctx, url, etag)
}

// Author asks once for each client; a client is a run's.
func (c *githubClient) Author(ctx context.Context, repo RepoRef) (int64, error) {
	base := apiBase(repo)
	if id, ok := c.self.Load(base); ok {
		return id.(int64), nil
	}
	var user struct {
		ID int64 `json:"id"`
	}
	if err := c.getJSON(ctx, base+"/user", &user); err != nil {
		var status statusError
		if refused := errors.As(err, &status) && status < 500; !refused && !errors.Is(err, errNoRepository) {
			return 0, err
		}
		slog.Debug("forge: the forge does not say whose the token is", "error", err)
		user.ID = 0
	}
	c.self.Store(base, user.ID)
	return user.ID, nil
}

// ListIssuesNewest has no since: an issue GitHub's clock put a moment before the
// cursor would be missing, and only that would say that it does not exist.
func (c *githubClient) ListIssuesNewest(ctx context.Context, repo RepoRef) (IssuePage, error) {
	return c.fetchIssues(ctx, fmt.Sprintf("%s/issues?state=all&sort=created&direction=desc&per_page=%d", repoURL(repo), perPage), "")
}

func (c *githubClient) ListIssuesPage(ctx context.Context, pageURL string) (IssuePage, error) {
	return c.fetchIssues(ctx, pageURL, "")
}

func (c *githubClient) fetchIssues(ctx context.Context, url, etag string) (IssuePage, error) {
	resp, err := c.do(ctx, url, etag)
	if err != nil {
		return IssuePage{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, bodyCap))
	if err != nil {
		return IssuePage{}, fmt.Errorf("forge: read issues body: %w", err)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return IssuePage{}, fmt.Errorf("forge: decode issues: %w", err)
	}

	next, err := nextOnOrigin(url, resp)
	if err != nil {
		return IssuePage{}, err
	}
	page := IssuePage{
		ETag:    resp.Header.Get("ETag"),
		NextURL: next,
		Issues:  make([]IssueRemote, 0, len(items)),
	}
	for i, item := range items {
		var it ghIssue
		err := json.Unmarshal(item, &it)
		if at := it.CreatedAt.Time; i == 0 || at.Before(page.Oldest) {
			page.Oldest = at
		}
		if err != nil {
			unread, pr := unreadEntry(item, entityKindIssue, "number", page.Listed, err)
			if pr {
				page.PRsSkipped++
				continue
			}
			page.Unread = append(page.Unread, unread)
			continue
		}
		if it.UpdatedAt.After(page.Listed) {
			page.Listed = it.UpdatedAt
		}
		if it.PullRequest != nil { // PR, not an issue — drop it (§4.5.1)
			page.PRsSkipped++
			continue
		}
		page.Issues = append(page.Issues, projectIssue(it))
	}
	return page, nil
}

// unreadEntry is what can be told of a listing's entry the client cannot read,
// for err: its number or id under key, and its stamp — or, without one it can
// read, the newest listed before it on the page, zero for none: the listing is
// ascending, so the next one that begins there carries the entry again. pr says
// that it is a pull request, which the listing would drop: the field that marks
// one holds an object. The error, which goes to the log, names the field and
// nothing of what it holds.
func unreadEntry(item json.RawMessage, kind, key string, before time.Time, err error) (r refusedEntity, pr bool) {
	r = refusedEntity{kind: kind, at: before, err: fmt.Errorf("forge: unreadable entry of the listing: %T", err)}
	var form *json.UnmarshalTypeError
	if errors.As(err, &form) {
		r.err = fmt.Errorf("forge: unreadable entry of the listing: %q is no %s", form.Field, form.Type)
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(item, &fields)
	_ = json.Unmarshal(fields[key], &r.id)
	r.marks = marksIn(string(item))
	var author anyUser
	_ = json.Unmarshal(fields["user"], &author)
	r.author = int64(author)
	if kind == entityKindComment {
		var issueURL string
		_ = json.Unmarshal(fields["issue_url"], &issueURL)
		r.issue = issueNumberFromURL(issueURL)
	}
	var at time.Time
	if json.Unmarshal(fields["updated_at"], &at) == nil && !at.IsZero() {
		r.at = at
	}
	return r, strings.HasPrefix(string(fields["pull_request"]), "{")
}

func projectIssue(it ghIssue) IssueRemote {
	iss := IssueRemote{
		Number:    it.Number,
		Title:     it.Title,
		Body:      it.Body,
		State:     it.State,
		UpdatedAt: it.UpdatedAt,
		Author:    int64(it.User),
	}
	for _, l := range it.Labels {
		iss.Labels = append(iss.Labels, l.Name)
	}
	for _, a := range it.Assignees {
		iss.Assignees = append(iss.Assignees, a.Login)
	}
	if it.Milestone != nil {
		iss.Milestone = it.Milestone.Title
	}
	return iss
}

// ── comments ───────────────────────────────────────────────────────────────.

type ghComment struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	UpdatedAt time.Time `json:"updated_at"`
	User      anyUser   `json:"user"`
	IssueURL  string    `json:"issue_url"` // .../issues/<number>
}

func (c *githubClient) ListCommentsSince(ctx context.Context, repo RepoRef, since time.Time, etag string) (CommentPage, error) {
	url := fmt.Sprintf("%s/repos/%s/%s/issues/comments?sort=updated&direction=asc&per_page=%d",
		apiBase(repo), repo.Owner, repo.Repo, perPage)
	if !since.IsZero() {
		url += "&since=" + since.UTC().Format(time.RFC3339)
	}
	return c.fetchComments(ctx, url, etag)
}

func (c *githubClient) ListIssueComments(ctx context.Context, repo RepoRef, issueNumber int64) (CommentPage, error) {
	return c.fetchComments(ctx, fmt.Sprintf("%s/issues/%d/comments?per_page=%d", repoURL(repo), issueNumber, perPage), "")
}

func (c *githubClient) ListCommentsPage(ctx context.Context, pageURL string) (CommentPage, error) {
	return c.fetchComments(ctx, pageURL, "")
}

func (c *githubClient) fetchComments(ctx context.Context, url, etag string) (CommentPage, error) {
	resp, err := c.do(ctx, url, etag)
	if err != nil {
		return CommentPage{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, bodyCap))
	if err != nil {
		return CommentPage{}, fmt.Errorf("forge: read comments body: %w", err)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return CommentPage{}, fmt.Errorf("forge: decode comments: %w", err)
	}
	next, err := nextOnOrigin(url, resp)
	if err != nil {
		return CommentPage{}, err
	}
	page := CommentPage{
		ETag:     resp.Header.Get("ETag"),
		NextURL:  next,
		Comments: make([]CommentRemote, 0, len(items)),
	}
	var listed time.Time
	for _, item := range items {
		var it ghComment
		if err := json.Unmarshal(item, &it); err != nil {
			unread, _ := unreadEntry(item, entityKindComment, "id", listed, err)
			page.Unread = append(page.Unread, unread)
			continue
		}
		listed = it.UpdatedAt
		page.Comments = append(page.Comments, CommentRemote{
			ID:          it.ID,
			IssueNumber: issueNumberFromURL(it.IssueURL),
			Body:        it.Body,
			UpdatedAt:   it.UpdatedAt,
			Author:      int64(it.User),
		})
	}
	return page, nil
}

func issueNumberFromURL(u string) int64 {
	i := strings.LastIndex(u, "/")
	if i < 0 || i+1 >= len(u) {
		return 0
	}
	n, _ := strconv.ParseInt(u[i+1:], 10, 64)
	return n
}

// nextOnOrigin is the page resp's Link header names as next (nextTarget,
// RFC 8288), "" when it names none, held to the origin of pageURL — the URL
// the client asked for, by induction the origin of the api_base the first
// page was built from. The next page is requested with the PAT, and its URL
// is the response's choice, so a target on another origin is refused like a
// redirect there (#459): GitHub paginates on api.github.com. The target is
// resolved against the URL that answered (RFC 8288 §3.1, RFC 3986 §5.1.3:
// after a redirect within the origin, the last one), and the origin rule
// judges the URL that is then requested — for GitHub's absolute targets the
// string it wrote. GitHub docs: pagination MUST follow the Link header, never
// a hand-built ?page= query. The target is not named in an error (§5.4).
func nextOnOrigin(pageURL string, resp *http.Response) (string, error) {
	target, err := nextTarget(resp.Header.Values("Link"))
	if err != nil || target == "" {
		return "", err
	}
	from, err := url.Parse(pageURL)
	if err != nil {
		return "", errNextOffOrigin
	}
	ref, err := url.Parse(target)
	if err != nil {
		return "", errLinkUnparseable
	}
	base := from
	if resp.Request != nil && resp.Request.URL != nil {
		base = resp.Request.URL
	}
	next := base.ResolveReference(ref)
	if httpx.OriginOf(from) != httpx.OriginOf(next) {
		return "", errNextOffOrigin
	}
	// The fragment never goes on the wire; without it, `<>`, `<#x>` or the
	// page's own URL request the page again (#474).
	next.Fragment, next.RawFragment = "", ""
	if next.RequestURI() == from.RequestURI() || next.RequestURI() == base.RequestURI() {
		return "", errNextIsSelf
	}
	return next.String(), nil
}
