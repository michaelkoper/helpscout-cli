package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// newTestServer points apiBase/tokenURL/cacheDir at a fake Help Scout for the
// duration of one test. handler receives every non-token request.
func newTestServer(t *testing.T, handler http.HandlerFunc) (server *httptest.Server, tokenCalls *int) {
	t.Helper()
	calls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPost {
			t.Errorf("token request method = %s, want POST", r.Method)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if got := r.PostForm.Get("grant_type"); got != "client_credentials" {
			t.Errorf("grant_type = %q, want client_credentials", got)
		}
		fmt.Fprintf(w, `{"access_token":"tok-%d","token_type":"bearer","expires_in":172800}`, calls)
	})
	mux.HandleFunc("/", handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	oldAPI, oldToken, oldCache := apiBase, tokenURL, cacheDir
	apiBase = srv.URL
	tokenURL = srv.URL + "/oauth2/token"
	cacheDir = t.TempDir()
	t.Cleanup(func() { apiBase, tokenURL, cacheDir = oldAPI, oldToken, oldCache })

	t.Setenv("HELPSCOUT_APP_ID", "test-id")
	t.Setenv("HELPSCOUT_APP_SECRET", "test-secret")
	return srv, &calls
}

func TestTokenIsCachedAcrossRequests(t *testing.T) {
	_, tokenCalls := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"_embedded":{"mailboxes":[]}}`)
	})

	for i := 0; i < 3; i++ {
		if _, err := get("/mailboxes", nil); err != nil {
			t.Fatal(err)
		}
	}
	if *tokenCalls != 1 {
		t.Errorf("token endpoint called %d times, want 1 (token should be cached)", *tokenCalls)
	}
}

func TestExpiredCachedTokenIsRetriedOnce(t *testing.T) {
	_, tokenCalls := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		// Only the freshly minted second token is accepted, simulating a
		// cached token that was revoked server-side.
		if r.Header.Get("Authorization") != "Bearer tok-2" {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":"invalid_token"}`)
			return
		}
		fmt.Fprint(w, `{"_embedded":{"mailboxes":[]}}`)
	})

	// Prime the cache with tok-1.
	if _, err := fetchToken(); err != nil {
		t.Fatal(err)
	}
	body, err := get("/mailboxes", nil)
	if err != nil {
		t.Fatalf("get after revoked token: %v", err)
	}
	if !strings.Contains(string(body), "mailboxes") {
		t.Errorf("unexpected body: %s", body)
	}
	if *tokenCalls != 2 {
		t.Errorf("token endpoint called %d times, want 2", *tokenCalls)
	}
}

func TestFetchConversationsPaginatesUntilLimit(t *testing.T) {
	var requestedPages []string
	_, _ = newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		requestedPages = append(requestedPages, page)
		conversations := `[{"id":1,"number":101},{"id":2,"number":102}]`
		fmt.Fprintf(w, `{"_embedded":{"conversations":%s},"page":{"number":%s,"totalPages":3}}`, conversations, page)
	})

	convs, err := fetchConversations(url.Values{}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(convs) != 5 {
		t.Errorf("got %d conversations, want 5", len(convs))
	}
	if len(requestedPages) != 3 || requestedPages[0] != "1" || requestedPages[2] != "3" {
		t.Errorf("requested pages = %v, want [1 2 3]", requestedPages)
	}
}

func TestFetchConversationsStopsAtLastPage(t *testing.T) {
	pages := 0
	_, _ = newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		pages++
		fmt.Fprint(w, `{"_embedded":{"conversations":[{"id":1,"number":101}]},"page":{"number":1,"totalPages":1}}`)
	})

	convs, err := fetchConversations(url.Values{}, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(convs) != 1 {
		t.Errorf("got %d conversations, want 1", len(convs))
	}
	if pages != 1 {
		t.Errorf("made %d page requests, want 1", pages)
	}
}

func TestCloseSendsStatusPatch(t *testing.T) {
	var gotMethod, gotPath, gotContentType, gotBody string
	_, _ = newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotContentType = r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusNoContent)
	})

	payload, _ := json.Marshal(map[string]string{"op": "replace", "path": "/status", "value": "closed"})
	if _, err := request(http.MethodPatch, "/conversations/2513", nil, payload); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPatch {
		t.Errorf("method = %s, want PATCH", gotMethod)
	}
	if gotPath != "/conversations/2513" {
		t.Errorf("path = %s, want /conversations/2513", gotPath)
	}
	if gotContentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", gotContentType)
	}
	for _, want := range []string{`"op":"replace"`, `"path":"/status"`, `"value":"closed"`} {
		if !strings.Contains(gotBody, want) {
			t.Errorf("body missing %s: %s", want, gotBody)
		}
	}
}

func TestCreateDraftPostsDraftReplyAndReturnsHeaders(t *testing.T) {
	var gotMethod, gotPath string
	var got struct {
		Subject   string `json:"subject"`
		Type      string `json:"type"`
		MailboxID int    `json:"mailboxId"`
		Customer  struct {
			Email string `json:"email"`
		} `json:"customer"`
		Threads []struct {
			Type  string `json:"type"`
			Text  string `json:"text"`
			Draft bool   `json:"draft"`
		} `json:"threads"`
	}
	_, _ = newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Resource-ID", "123")
		w.Header().Set("Web-Location", "https://secure.helpscout.net/conversation/123/89")
		w.WriteHeader(http.StatusCreated)
	})

	id, webURL, err := createDraft(293809, draftCustomer{Email: "jane@example.com"}, "Hello", "<p>Hi Jane</p>")
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || gotPath != "/conversations" {
		t.Errorf("request = %s %s, want POST /conversations", gotMethod, gotPath)
	}
	if got.Subject != "Hello" || got.Type != "email" || got.MailboxID != 293809 || got.Customer.Email != "jane@example.com" {
		t.Errorf("unexpected conversation fields: %+v", got)
	}
	if len(got.Threads) != 1 || got.Threads[0].Type != "reply" || !got.Threads[0].Draft || got.Threads[0].Text != "<p>Hi Jane</p>" {
		t.Errorf("want one draft reply thread, got %+v", got.Threads)
	}
	if id != "123" || webURL != "https://secure.helpscout.net/conversation/123/89" {
		t.Errorf("id, webURL = %q, %q", id, webURL)
	}
}

func TestPrintConversationTable(t *testing.T) {
	raw := json.RawMessage(`{
		"id": 2513,
		"number": 421,
		"subject": "Cannot export proposal as PDF",
		"status": "active",
		"createdAt": "2026-07-08T09:14:00Z",
		"primaryCustomer": {"first": "Jane", "last": "Doe", "email": "jane@example.com"}
	}`)
	var buf bytes.Buffer
	printConversationTable(&buf, []json.RawMessage{raw})

	out := buf.String()
	for _, want := range []string{"NUMBER", "421", "active", "Jane Doe", "Cannot export proposal as PDF"} {
		if !strings.Contains(out, want) {
			t.Errorf("table output missing %q:\n%s", want, out)
		}
	}
}

func TestCustomerLabelFallsBackToEmail(t *testing.T) {
	var c conversation
	c.PrimaryCustomer.Email = "jane@example.com"
	if got := customerLabel(c); got != "jane@example.com" {
		t.Errorf("customerLabel = %q, want email fallback", got)
	}
}

func TestStripHTML(t *testing.T) {
	cases := []struct{ in, want string }{
		{"<p>Hello <b>world</b></p>", "Hello world"},
		{"line one<br>line two<br/>line three", "line one\nline two\nline three"},
		{"<div>a</div><div>b</div>", "a\nb"},
		{"&amp; &lt;tags&gt; stay text", "& <tags> stay text"},
		{"<p>a</p>\n\n\n<p>b</p>", "a\n\nb"},
	}
	for _, tc := range cases {
		if got := stripHTML(tc.in); got != tc.want {
			t.Errorf("stripHTML(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("short", 10); got != "short" {
		t.Errorf("truncate short = %q", got)
	}
	long := strings.Repeat("a", 70)
	got := truncate(long, 60)
	if len([]rune(got)) != 60 || !strings.HasSuffix(got, "…") {
		t.Errorf("truncate long = %q (%d runes)", got, len([]rune(got)))
	}
}

func TestParseInterspersedReadsFlagsAfterTheID(t *testing.T) {
	for _, args := range [][]string{
		{"2513", "--status=active"},
		{"--status=active", "2513"},
	} {
		fs := flag.NewFlagSet("close", flag.ContinueOnError)
		status := fs.String("status", "closed", "")
		pos, err := parseInterspersed(fs, args)
		if err != nil {
			t.Fatal(err)
		}
		if *status != "active" || len(pos) != 1 || pos[0] != "2513" {
			t.Errorf("%v: status = %q, positionals = %v; want active, [2513]", args, *status, pos)
		}
	}
}

func TestFetchSourceDefaultsToFirstCustomerThread(t *testing.T) {
	var sourcePath string
	_, _ = newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/conversations/7":
			fmt.Fprint(w, `{"_embedded":{"threads":[
				{"id":30,"type":"customer","createdAt":"2026-12-09T10:00:00Z"},
				{"id":20,"type":"note","createdAt":"2026-12-08T09:00:00Z"},
				{"id":10,"type":"customer","createdAt":"2026-12-08T10:00:00Z"}]}}`)
		case strings.HasSuffix(r.URL.Path, "/original-source"):
			sourcePath = r.URL.Path
			fmt.Fprint(w, `{"original":"From: a@example.com\r\nList-Unsubscribe: <https://example.com/u>\r\n\r\nHi"}`)
		default:
			http.NotFound(w, r)
		}
	})

	src, err := fetchSource("7", "")
	if err != nil {
		t.Fatal(err)
	}
	if sourcePath != "/conversations/7/threads/10/original-source" {
		t.Errorf("fetched %s, want the oldest customer thread (10)", sourcePath)
	}
	if !strings.Contains(src, "List-Unsubscribe: <https://example.com/u>") {
		t.Errorf("source = %q", src)
	}
}
