package forge

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeGitHub serves the issue listing of one repository the way GitHub does
// for the pull: items updated at or after `since`, ascending by updated_at,
// pageSize per page, and a Link header naming the next page. link renders
// the header field lines for a next-page URL, so a test chooses the spelling
// (#474: RFC 8288 allows more than the one GitHub uses). The comments
// listing answers the comments the fake holds on one page. With etags, a
// page of either listing carries an ETag derived from its body, as GitHub's
// do, and a matching If-None-Match is answered 304.
//
// It also takes the push's writes the way GitHub does (#491): a PATCH of an
// issue changes the fields it carries and moves the issue's updated_at, a
// POST creates an issue under the next number. A test can edit an issue on
// the forge (edit) and read what the forge holds (issue). seam installs
// functions that run inside the next issue PATCH: before while the request
// is on the wire and has not landed, after once it landed and before the
// response leaves — the window between a push's PATCH and its advance.
//
// A write is answered as GitHub answers it, with the entity it left and
// that entity's updated_at (#509); stampAnswer makes the answer carry no
// updated_at or one that does not parse. Comments are held, listed and
// patched like issues (comment), on the same clock.
//
// client is the production client pointed at the fake, and it dials the
// fake's listener only: a request to any other host — api.github.com when a
// test leaves the api_base empty — is refused before a byte leaves and fails
// the test.
type fakeGitHub struct {
	srv      *httptest.Server
	pageSize int
	link     func(next string) []string
	etags    bool
	http     *http.Client

	commentPages atomic.Int64 // comment-listing requests served
	foreignDials atomic.Int64 // dials to a host other than the fake, refused
	syncCalls    atomic.Int64 // calls a run made on syncClient (fakegithub_rebase_integration_test.go)

	mu          sync.Mutex
	issues      []fakeIssue
	comments    []fakeComment
	patches     []fakePatch // issue PATCHes that landed, in landing order
	before      func()      // one-shot seam of the next issue PATCH
	after       func()
	commentNext func() // one-shot seam after the next comment PATCH landed, before its answer (commentSeam)
	commentPage int    // comments per listing page; 0 = one page (setCommentPages)
	commentHold func(page int) // runs before a comment listing page is served (nil = none)
	stampAnswer fakeStampAnswer
	pageHolds   map[int]chan struct{} // issue-listing pages held until closed (holdPage)
	pagesServed atomic.Int64          // issue-listing requests served
	auths       []string              // the Authorization header of every request, in order
	moved       map[int64]string      // removed issues a write is redirected for, by number
	movedStatus int                   // the status of that redirect, 0 for GitHub's 301 (setMovedStatus)
	elsewhere   []string              // writes that arrived below /repos/o/elsewhere
	entry       func(map[string]any)  // changes an entry of a listing before it is served (setEntry)
	repository  string                // the answer to GET /repos/o/r; "" is a 404 (setRepository)
	repoAsks    int                   // GET /repos/o/r so far
	refusals    map[string]refusal    // the answer to a write of an entity that is refused (refuse)
	afterLook   func()                // one-shot seam of the next GET of one entity, before its answer leaves
	loss        loss                  // what becomes of the next create, one-shot (loseCreate)
	account     int64                 // whose the token is (GET /user), and so what is created with it; 0 for a token that does not say
	commentsBad int                   // when set, the status the comments of one issue fail with (setCommentsStatus)
	badFrom     int                   // from which page of them on
	accountBad  int                   // when set, the status GET /user fails with
	stranger    int64                 // whose the entities are that a test puts there, 0 for nobody's
	repoStatus  int                   // when set, the status GET /repos/o/r fails with (failRepository)
}

// refusal is the answer to a write the fake refuses; body "" is GitHub's form of one.
type refusal struct {
	status int
	body   string
}

// loss is what the fake does with a create beside answering it.
type loss int

const (
	lossNone    loss = iota
	loss502          // it lands, and the answer is a 502
	lossCut          // it lands, and the connection ends
	lossSilence      // it lands, and no answer comes until the client gives up
	lossHalf         // it lands, and the answer ends in the middle
	lossBefore       // it does not land, and the answer is a 502
)

// fakeStampAnswer is what a write's answer carries as updated_at.
type fakeStampAnswer int

const (
	fakeStampServed     fakeStampAnswer = iota // the entity's updated_at, as GitHub answers
	fakeStampAbsent                            // no updated_at field
	fakeStampUnreadable                        // an updated_at that is no timestamp
)

// fakeComment is one issue comment as the forge holds it.
type fakeComment struct {
	ID      int64
	Issue   int64
	Body    string
	Updated time.Time
	Created time.Time // as fakeIssue.Created
	Author  int64     // as fakeIssue.Author
}

// fakeIssue is one issue as the forge holds it. A zero Title, State is served
// as "issue <n>", "open".
type fakeIssue struct {
	Number    int64
	Updated   time.Time
	Created   time.Time // zero: listed without a created_at
	Author    int64     // zero: listed without a user
	PR        bool      // listed with a pull_request field, as GitHub lists pull requests
	Title     string
	Body      string
	State     string
	Labels    []string
	Assignees []string
}

// fakePatch is one issue PATCH as the forge received it.
type fakePatch struct {
	Number int64
	Fields map[string]json.RawMessage
}

// repositoryA is the repository a fake answers for unless a test says otherwise.
const (
	repositoryA = `{"id":71,"created_at":"2020-01-02T03:04:05Z","url":"` + fakeAPI + `/repos/o/r"}`
	fakeAPI     = "https://api.fake.test" // in the url fields of its answers
)

func newFakeGitHub(t *testing.T, pageSize int, link func(next string) []string, issues ...fakeIssue) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{pageSize: pageSize, link: link, issues: issues, repository: repositoryA}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	f.http = dialGuardedClient(t, f.srv, &f.foreignDials)
	return f
}

// dialGuardedClient is an HTTP client that dials srv only: a dial to any
// other address is refused and counted in foreign, and the test fails at
// its end when one happened. srv.Client() dials wherever a URL points — a
// next link to another host would leave the test machine (issue #509).
func dialGuardedClient(t *testing.T, srv *httptest.Server, foreign *atomic.Int64) *http.Client {
	t.Helper()
	own := srv.Listener.Addr().String()
	tr := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != own {
			foreign.Add(1)
			return nil, fmt.Errorf("fake forge: refused a dial to %s, a host other than the fake", addr)
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		if n := foreign.Load(); n > 0 {
			t.Errorf("%d request(s) of the test went to a host other than the fake forge", n)
		}
	})
	return &http.Client{Transport: tr}
}

// quotedNext is GitHub's own spelling.
func quotedNext(next string) []string { return []string{`<` + next + `>; rel="next"`} }

func (f *fakeGitHub) repo() RepoRef { return RepoRef{Owner: "o", Repo: "r", APIBase: f.srv.URL} }

// client is the production GitHub client pointed at the fake; it reaches no
// other host (see fakeGitHub).
func (f *fakeGitHub) client() *githubClient { return &githubClient{http: f.http} }

// setEntry installs what changes the entries of both listings as they are
// served: a forge whose JSON is not GitHub's. nil serves them as they are.
func (f *fakeGitHub) setEntry(change func(map[string]any)) {
	f.mu.Lock()
	f.entry = change
	f.mu.Unlock()
}

// setStampAnswer sets what the answers of the writes from now on carry as
// updated_at.
func (f *fakeGitHub) setStampAnswer(a fakeStampAnswer) {
	f.mu.Lock()
	f.stampAnswer = a
	f.mu.Unlock()
}

// addComment puts comment id on issue n, as a remote user writes it, and
// returns its updated_at.
func (f *fakeGitHub) addComment(id, n int64, body string) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	at := f.nextUpdated()
	f.comments = append(f.comments, fakeComment{ID: id, Issue: n, Body: body, Updated: at, Created: at, Author: f.stranger})
	return at
}

// editComment changes comment id's body on the forge, as a remote user
// does, and moves its updated_at, which it returns.
func (f *fakeGitHub) editComment(t *testing.T, id int64, body string) time.Time {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.comments {
		if f.comments[i].ID == id {
			f.comments[i].Body = body
			f.comments[i].Updated = f.nextUpdated()
			return f.comments[i].Updated
		}
	}
	t.Fatalf("the fake forge holds no comment %d", id)
	return time.Time{}
}

// addIssue puts another issue on the forge.
func (f *fakeGitHub) addIssue(it fakeIssue) {
	f.mu.Lock()
	if it.Author == 0 {
		it.Author = f.stranger
	}
	f.issues = append(f.issues, it)
	f.mu.Unlock()
}

// comment returns a copy of what the forge holds for comment id.
func (f *fakeGitHub) comment(t *testing.T, id int64) fakeComment {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.comments {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("the fake forge holds no comment %d", id)
	return fakeComment{}
}

// seam arms the next issue PATCH (see fakeGitHub).
func (f *fakeGitHub) seam(before, after func()) {
	f.mu.Lock()
	f.before, f.after = before, after
	f.mu.Unlock()
}

// commentSeam arms the next comment PATCH: after runs once the PATCH
// landed, before the forge answers it.
func (f *fakeGitHub) commentSeam(after func()) {
	f.mu.Lock()
	f.commentNext = after
	f.mu.Unlock()
}

// setCommentPages makes the comment listing answer n comments per page,
// with a next link as the issue listing has (issue #509, P7 of PR #529).
func (f *fakeGitHub) setCommentPages(n int) {
	f.mu.Lock()
	f.commentPage = n
	f.mu.Unlock()
}

// holdPage makes the issue listing's page n (of any listing) wait until
// release is closed or the client gives the request up — a forge that does
// not answer a page (issue #474).
func (f *fakeGitHub) holdPage(n int, release chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pageHolds == nil {
		f.pageHolds = map[int]chan struct{}{}
	}
	f.pageHolds[n] = release
}

// remove takes issue n off the forge, as a delete or a transfer to another
// repository does: the listing no longer carries it, and a PATCH of it is
// answered 404 — or, with movedTo (a transfer), 301 to that path, as GitHub
// redirects a transferred issue (issue #509).
func (f *fakeGitHub) remove(t *testing.T, n int64, movedTo string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.issues {
		if f.issues[i].Number == n {
			f.issues = append(f.issues[:i], f.issues[i+1:]...)
			if movedTo != "" {
				if f.moved == nil {
					f.moved = map[int64]string{}
				}
				f.moved[n] = movedTo
			}
			return
		}
	}
	t.Fatalf("the fake forge holds no issue #%d", n)
}

// issue returns a copy of what the forge holds for issue n.
func (f *fakeGitHub) issue(t *testing.T, n int64) fakeIssue {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, it := range f.issues {
		if it.Number == n {
			it.Labels = append([]string(nil), it.Labels...)
			return it
		}
	}
	t.Fatalf("the fake forge holds no issue #%d", n)
	return fakeIssue{}
}

// edit changes issue n on the forge, as a remote user does, and moves its
// updated_at.
func (f *fakeGitHub) edit(t *testing.T, n int64, change func(*fakeIssue)) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.issues {
		if f.issues[i].Number == n {
			change(&f.issues[i])
			f.issues[i].Updated = f.nextUpdated()
			return
		}
	}
	t.Fatalf("the fake forge holds no issue #%d", n)
}

// editInSecond changes issue n like edit but keeps its updated_at: a second
// write within the same second, which GitHub's updated_at (whole seconds)
// cannot tell from the first.
func (f *fakeGitHub) editInSecond(t *testing.T, n int64, change func(*fakeIssue)) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.issues {
		if f.issues[i].Number == n {
			at := f.issues[i].Updated
			change(&f.issues[i])
			f.issues[i].Updated = at
			return
		}
	}
	t.Fatalf("the fake forge holds no issue #%d", n)
}

// editAt changes issue n like edit and gives it the updated_at at — earlier
// than before when the forge's clock went back (a restore, a clock set back).
func (f *fakeGitHub) editAt(t *testing.T, n int64, at time.Time, change func(*fakeIssue)) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.issues {
		if f.issues[i].Number == n {
			change(&f.issues[i])
			f.issues[i].Updated = at
			return
		}
	}
	t.Fatalf("the fake forge holds no issue #%d", n)
}

// setETags makes the listing carry ETags and answer a matching If-None-Match
// with 304, as GitHub does.
func (f *fakeGitHub) setETags() {
	f.mu.Lock()
	f.etags = true
	f.mu.Unlock()
}

// landed returns the issue PATCHes that landed so far.
func (f *fakeGitHub) landed() []fakePatch {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakePatch(nil), f.patches...)
}

// nextUpdated is one second past the newest updated_at the forge holds, so a
// write is always the newest item of the listing. Caller holds mu.
func (f *fakeGitHub) nextUpdated() time.Time {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, it := range f.issues {
		if it.Updated.After(at) {
			at = it.Updated
		}
	}
	for _, c := range f.comments {
		if c.Updated.After(at) {
			at = c.Updated
		}
	}
	return at.Add(time.Second)
}

// answer writes a write's answer: the entity's fields and its updated_at as
// stampAnswer says. Caller holds no lock.
func (f *fakeGitHub) answer(w http.ResponseWriter, status int, fields map[string]any, updated time.Time) {
	f.mu.Lock()
	mode := f.stampAnswer
	f.mu.Unlock()
	switch mode {
	case fakeStampServed:
		fields["updated_at"] = updated.UTC().Format(time.RFC3339)
	case fakeStampUnreadable:
		fields["updated_at"] = "yesterday"
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(fields)
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	f.mu.Unlock()
	entity, below := strings.CutPrefix(r.URL.Path, "/repos/o/r/")
	f.mu.Lock()
	refusal := f.refusals[entity]
	f.mu.Unlock()
	switch {
	case r.Method != http.MethodGet && refusal.status != 0:
		f.mu.Lock()
		before := f.before
		f.before = nil
		f.mu.Unlock()
		if before != nil {
			before()
		}
		if refusal.status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "1800")
		}
		http.Error(w, cmp.Or(refusal.body, `{"message":"refused"}`), refusal.status)
	case r.Method != http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/o/elsewhere/"):
		f.mu.Lock()
		f.elsewhere = append(f.elsewhere, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		_, _ = fmt.Fprint(w, `{"number":1,"id":1}`)
	case r.Method == http.MethodGet && r.URL.Path == "/repos/o/elsewhere/issues/1":
		_, _ = fmt.Fprintf(w, `{"number":1,"url":%q}`, fakeAPI+r.URL.Path)
	case r.Method == http.MethodGet && below && entity != "issues/comments" && strings.HasPrefix(entity, "issues/") && strings.HasSuffix(entity, "/comments"):
		n, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(entity, "issues/"), "/comments"), 10, 64)
		f.serveCommentsOn(w, r, n)
	case r.Method == http.MethodGet && below && entity != "issues" && entity != "issues/comments":
		f.serveEntity(w, r, entity)
	case r.Method == http.MethodGet && r.URL.Path == "/user" && f.accountBad != 0:
		http.Error(w, "no account", f.accountBad)
	case r.Method == http.MethodGet && r.URL.Path == "/user" && f.account != 0:
		_, _ = fmt.Fprintf(w, `{"id":%d}`, f.account)
	case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r":
		f.serveRepository(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues/comments":
		f.commentPages.Add(1)
		f.serveCommentListing(w, r)
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/comments/"):
		f.serveCommentPatch(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues":
		f.serveListing(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues":
		f.serveCreate(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/") && strings.HasSuffix(r.URL.Path, "/comments"):
		f.serveCommentCreate(w, r)
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/"):
		f.servePatch(w, r)
	default:
		http.NotFound(w, r)
	}
}

// refuse makes a write of entity fail with status, 0 for no longer: a PATCH of
// issues/<n> or issues/comments/<id>, a POST to issues or issues/<n>/comments.
func (f *fakeGitHub) refuse(entity string, status int) { f.refuseWith(entity, status, "") }

// refuseWith is refuse with the body of the answer.
func (f *fakeGitHub) refuseWith(entity string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refusals == nil {
		f.refusals = map[string]refusal{}
	}
	f.refusals[entity] = refusal{status, body}
}

// setMovedStatus sets the status a write of a transferred issue is redirected with.
func (f *fakeGitHub) setMovedStatus(status int) {
	f.mu.Lock()
	f.movedStatus = status
	f.mu.Unlock()
}

// elsewhereWrites is the writes that arrived in the repository beside this one.
func (f *fakeGitHub) elsewhereWrites() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.elsewhere)
}

// titled counts the issues whose title is title.
func (f *fakeGitHub) titled(title string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, it := range f.issues {
		if it.Title == title {
			n++
		}
	}
	return n
}

// posted is the comments whose body is body.
func (f *fakeGitHub) posted(body string) (on []fakeComment) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.comments {
		if withoutMark(c.Body) == body {
			on = append(on, c)
		}
	}
	return on
}

// loseCreate has the next create end in how.
func (f *fakeGitHub) loseCreate(how loss) {
	f.mu.Lock()
	f.loss = how
	f.mu.Unlock()
}

// lost carries out the loss armed for a create, landed or about to, and says
// whether that was the answer.
func (f *fakeGitHub) lost(w http.ResponseWriter, r *http.Request, landed bool) bool {
	f.mu.Lock()
	how := f.loss
	if how == lossNone || landed == (how == lossBefore) {
		f.mu.Unlock()
		return false
	}
	f.loss = lossNone
	f.mu.Unlock()
	switch how {
	case loss502, lossBefore:
		http.Error(w, "the server took too long", http.StatusBadGateway)
	case lossSilence:
		<-r.Context().Done()
	case lossHalf:
		_, _ = fmt.Fprint(w, `{"number":`)
	default:
		panic(http.ErrAbortHandler)
	}
	return true
}

// removeComment deletes comment id.
func (f *fakeGitHub) removeComment(id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments = slices.DeleteFunc(f.comments, func(c fakeComment) bool { return c.ID == id })
}

// serveEntity answers for one issue or comment, for one that was transferred
// with the redirect to what it became.
func (f *fakeGitHub) serveEntity(w http.ResponseWriter, r *http.Request, entity string) {
	f.mu.Lock()
	held, movedTo := false, ""
	if id, comment := strings.CutPrefix(entity, "issues/comments/"); comment {
		held = slices.ContainsFunc(f.comments, func(c fakeComment) bool { return strconv.FormatInt(c.ID, 10) == id })
	} else {
		n, _ := strconv.ParseInt(strings.TrimPrefix(entity, "issues/"), 10, 64)
		held = slices.ContainsFunc(f.issues, func(it fakeIssue) bool { return it.Number == n })
		movedTo = f.moved[n]
	}
	after := f.afterLook
	f.afterLook = nil
	f.mu.Unlock()
	if after != nil {
		after()
	}
	switch {
	case held:
		_, _ = fmt.Fprintf(w, `{"url":%q}`, fakeAPI+r.URL.Path)
	case movedTo != "":
		http.Redirect(w, r, movedTo, http.StatusMovedPermanently)
	default:
		http.NotFound(w, r)
	}
}

// setRepository makes the fake answer for its repository with body.
func (f *fakeGitHub) setRepository(body string) {
	f.mu.Lock()
	f.repository = body
	f.mu.Unlock()
}

// failRepository makes GET /repos/o/r fail with status; 0 ends it.
func (f *fakeGitHub) failRepository(status int) {
	f.mu.Lock()
	f.repoStatus = status
	f.mu.Unlock()
}

func (f *fakeGitHub) serveRepository(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	body, status := f.repository, f.repoStatus
	f.repoAsks++
	f.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	if body == "" {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write([]byte(body))
}

// setCommentsStatus makes the listing of one issue's comments fail with status from
// page on, 0 for no longer.
func (f *fakeGitHub) setCommentsStatus(status, page int) {
	f.mu.Lock()
	f.commentsBad, f.badFrom = status, page
	f.mu.Unlock()
}

// pageOf is the page of a listing r asks for.
func pageOf(r *http.Request) int {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	return max(1, page)
}

// serveCommentsOn lists the comments of issue n, the first one first (GitHub's
// /repos/{owner}/{repo}/issues/{n}/comments).
func (f *fakeGitHub) serveCommentsOn(w http.ResponseWriter, r *http.Request, n int64) {
	f.mu.Lock()
	if status, page := f.commentsBad, pageOf(r); status != 0 && page >= f.badFrom {
		f.mu.Unlock()
		http.Error(w, "no comments", status)
		return
	}
	held := slices.ContainsFunc(f.issues, func(it fakeIssue) bool { return it.Number == n })
	var match []fakeComment
	for _, c := range f.comments {
		if c.Issue == n {
			match = append(match, c)
		}
	}
	f.mu.Unlock()
	if !held {
		http.NotFound(w, r)
		return
	}
	sort.SliceStable(match, func(i, j int) bool { return match[i].ID < match[j].ID })
	f.serveComments(w, r, match)
}

// serveCommentListing lists the comments updated at or after since,
// ascending by updated_at, on one page (GitHub's
// /repos/{owner}/{repo}/issues/comments?sort=updated&direction=asc&since=).
func (f *fakeGitHub) serveCommentListing(w http.ResponseWriter, r *http.Request) {
	var since time.Time
	if s := r.URL.Query().Get("since"); s != "" {
		since, _ = time.Parse(time.RFC3339, s)
	}
	f.mu.Lock()
	var match []fakeComment
	for _, c := range f.comments {
		if !c.Updated.Before(since) {
			match = append(match, c)
		}
	}
	f.mu.Unlock()
	sort.SliceStable(match, func(i, j int) bool {
		if !match[i].Updated.Equal(match[j].Updated) {
			return match[i].Updated.Before(match[j].Updated)
		}
		return match[i].ID < match[j].ID
	})
	f.serveComments(w, r, match)
}

// serveComments answers the page of match r asks for.
func (f *fakeGitHub) serveComments(w http.ResponseWriter, r *http.Request, match []fakeComment) {
	f.mu.Lock()
	per, hook := f.commentPage, f.commentHold
	f.mu.Unlock()
	if per > 0 {
		q := r.URL.Query()
		page, _ := strconv.Atoi(q.Get("page"))
		if page < 1 {
			page = 1
		}
		if hook != nil {
			hook(page)
		}
		lo, hi := min((page-1)*per, len(match)), min(page*per, len(match))
		if hi < len(match) {
			q.Set("page", strconv.Itoa(page+1))
			for _, line := range f.link(f.srv.URL + r.URL.Path + "?" + q.Encode()) {
				w.Header().Add("Link", line)
			}
		}
		match = match[lo:hi]
	}
	items := make([]map[string]any, 0, len(match))
	for _, c := range match {
		item := map[string]any{
			"id": c.ID, "body": c.Body, "updated_at": c.Updated.UTC().Format(time.RFC3339),
			"issue_url": f.srv.URL + "/repos/o/r/issues/" + strconv.FormatInt(c.Issue, 10),
		}
		origin(item, c.Created, c.Author)
		items = append(items, item)
	}
	f.writeListing(w, r, items)
}

// origin puts when and by whom an entity was created into its entry of a listing.
func origin(item map[string]any, created time.Time, author int64) {
	if !created.IsZero() {
		item["created_at"] = created.UTC().Format(time.RFC3339)
	}
	if author != 0 {
		item["user"] = map[string]any{"login": "u" + strconv.FormatInt(author, 10), "id": author}
	}
}

// writeListing writes a listing's body; with etags it carries an ETag
// derived from the body, and a matching If-None-Match is answered 304, as
// GitHub answers both listings.
func (f *fakeGitHub) writeListing(w http.ResponseWriter, r *http.Request, items []map[string]any) {
	f.mu.Lock()
	etags, entry := f.etags, f.entry
	f.mu.Unlock()
	if entry != nil {
		for _, it := range items {
			entry(it)
		}
	}
	body, _ := json.Marshal(items)
	if etags {
		sum := sha256.Sum256(body)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
	}
	_, _ = w.Write(body)
}

// serveCommentCreate creates a comment on the issue the path names, under
// the next comment id. An issue that was removed answers as its PATCH does.
func (f *fakeGitHub) serveCommentCreate(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/o/r/issues/"), "/comments"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var in struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	movedTo, movedStatus, held := f.moved[n], f.movedStatus, slices.ContainsFunc(f.issues, func(it fakeIssue) bool { return it.Number == n })
	f.mu.Unlock()
	switch {
	case !held && movedTo != "":
		http.Redirect(w, r, movedTo+"/comments", cmp.Or(movedStatus, http.StatusMovedPermanently))
		return
	case !held:
		http.NotFound(w, r)
		return
	}
	if f.lost(w, r, false) {
		return
	}
	f.mu.Lock()
	id := int64(900)
	for _, c := range f.comments {
		id = max(id, c.ID+1)
	}
	at := f.nextUpdated()
	f.comments = append(f.comments, fakeComment{ID: id, Issue: n, Body: in.Body, Updated: at, Created: at, Author: f.account})
	f.mu.Unlock()
	if f.lost(w, r, true) {
		return
	}
	f.answer(w, http.StatusCreated, map[string]any{"id": id, "body": in.Body}, at)
}

// serveCommentPatch applies a comment PATCH (its body) and moves the
// comment's updated_at.
func (f *fakeGitHub) serveCommentPatch(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/repos/o/r/issues/comments/"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var in struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	var out *fakeComment
	for i := range f.comments {
		if f.comments[i].ID == id {
			f.comments[i].Body = in.Body
			f.comments[i].Updated = f.nextUpdated()
			c := f.comments[i]
			out = &c
		}
	}
	next := f.commentNext
	f.commentNext = nil
	f.mu.Unlock()
	if out == nil {
		http.NotFound(w, r)
		return
	}
	if next != nil {
		next()
	}
	f.answer(w, http.StatusOK, map[string]any{"id": out.ID, "body": out.Body}, out.Updated)
}

func (f *fakeGitHub) serveCreate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title     string   `json:"title"`
		Body      string   `json:"body"`
		Labels    []string `json:"labels"`
		Assignees []string `json:"assignees"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if f.lost(w, r, false) {
		return
	}
	f.mu.Lock()
	var n int64
	for _, it := range f.issues {
		n = max(n, it.Number)
	}
	n++
	at := f.nextUpdated()
	f.issues = append(f.issues, fakeIssue{Number: n, Updated: at, Created: at, Author: f.account, Title: in.Title, Body: in.Body,
		State: "open", Labels: in.Labels, Assignees: in.Assignees})
	f.mu.Unlock()
	if f.lost(w, r, true) {
		return
	}
	f.answer(w, http.StatusCreated, map[string]any{"number": n, "title": in.Title, "state": "open"}, at)
}

// servePatch applies an issue PATCH. The seams run outside the lock: they
// may write to the forge themselves (another instance's PATCH).
func (f *fakeGitHub) servePatch(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/repos/o/r/issues/"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var fields map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if raw, ok := fields["state"]; ok {
		var st string
		if err := json.Unmarshal(raw, &st); err != nil || (st != "open" && st != "closed") {
			// GitHub answers a state outside open/closed with 422.
			http.Error(w, `{"message":"Validation Failed"}`, http.StatusUnprocessableEntity)
			return
		}
	}
	f.mu.Lock()
	before, after := f.before, f.after
	f.before, f.after = nil, nil
	f.mu.Unlock()
	if before != nil {
		before()
	}
	f.mu.Lock()
	found := false
	var landed fakeIssue
	for i := range f.issues {
		if f.issues[i].Number != n {
			continue
		}
		found = true
		it := &f.issues[i]
		it.Title, it.State = it.servedTitle(), it.servedState()
		for k, v := range fields {
			switch k {
			case "title":
				_ = json.Unmarshal(v, &it.Title)
			case "body":
				_ = json.Unmarshal(v, &it.Body)
			case "state":
				_ = json.Unmarshal(v, &it.State)
			case "labels":
				_ = json.Unmarshal(v, &it.Labels)
			case "assignees":
				_ = json.Unmarshal(v, &it.Assignees)
			}
		}
		it.Updated = f.nextUpdated()
		f.patches = append(f.patches, fakePatch{Number: n, Fields: fields})
		landed = *it
	}
	movedTo, movedStatus := f.moved[n], f.movedStatus
	f.mu.Unlock()
	if !found && movedTo != "" {
		http.Redirect(w, r, movedTo, cmp.Or(movedStatus, http.StatusMovedPermanently))
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	if after != nil {
		after()
	}
	f.answer(w, http.StatusOK, map[string]any{"number": n, "title": landed.Title, "state": landed.State}, landed.Updated)
}

func (it fakeIssue) servedTitle() string {
	if it.Title == "" {
		return "issue " + strconv.FormatInt(it.Number, 10)
	}
	return it.Title
}

func (it fakeIssue) servedState() string {
	if it.State == "" {
		return "open"
	}
	return it.State
}

func (f *fakeGitHub) serveListing(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var since time.Time
	if s := q.Get("since"); s != "" {
		since, _ = time.Parse(time.RFC3339, s)
	}
	page, _ := strconv.Atoi(q.Get("page"))
	if page < 1 {
		page = 1
	}
	f.pagesServed.Add(1)
	f.mu.Lock()
	hold := f.pageHolds[page]
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-r.Context().Done():
			return // the client gave the request up
		}
	}

	f.mu.Lock()
	var match []fakeIssue
	for _, it := range f.issues {
		if !it.Updated.Before(since) {
			match = append(match, it)
		}
	}
	f.mu.Unlock()
	sort.SliceStable(match, func(i, j int) bool {
		switch {
		case q.Get("sort") == "created": // and descending
			return match[i].Number > match[j].Number
		case !match[i].Updated.Equal(match[j].Updated):
			return match[i].Updated.Before(match[j].Updated)
		}
		return match[i].Number < match[j].Number
	})

	lo := (page - 1) * f.pageSize
	hi := lo + f.pageSize
	if lo > len(match) {
		lo = len(match)
	}
	if hi > len(match) {
		hi = len(match)
	}
	if hi < len(match) {
		nq := url.Values{}
		for k, v := range q {
			nq[k] = v
		}
		nq.Set("page", strconv.Itoa(page+1))
		for _, line := range f.link(f.srv.URL + r.URL.Path + "?" + nq.Encode()) {
			w.Header().Add("Link", line)
		}
	}
	items := make([]map[string]any, 0, hi-lo)
	for _, it := range match[lo:hi] {
		labels := make([]map[string]string, 0, len(it.Labels))
		for _, l := range it.Labels {
			labels = append(labels, map[string]string{"name": l})
		}
		assignees := make([]map[string]string, 0, len(it.Assignees))
		for _, a := range it.Assignees {
			assignees = append(assignees, map[string]string{"login": a})
		}
		item := map[string]any{
			"number": it.Number, "title": it.servedTitle(),
			"body": it.Body, "state": it.servedState(), "updated_at": it.Updated.UTC().Format(time.RFC3339),
			"labels": labels, "assignees": assignees,
		}
		origin(item, it.Created, it.Author)
		if it.PR {
			item["pull_request"] = map[string]any{"url": "https://example.com/pulls/" + strconv.FormatInt(it.Number, 10)}
		}
		items = append(items, item)
	}
	f.writeListing(w, r, items)
}
