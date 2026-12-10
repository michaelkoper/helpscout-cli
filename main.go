package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/joho/godotenv"
)

var (
	apiBase  = "https://api.helpscout.net/v2"
	tokenURL = "https://api.helpscout.net/v2/oauth2/token"
	cacheDir = "" // defaults to os.UserCacheDir()/helpscout-cli; overridable in tests
)

func main() {
	_ = godotenv.Load()

	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		usage()
		return
	}

	switch cmd {
	case "mailboxes":
		runMailboxes()
	case "latest":
		runLatest(args)
	case "conversations":
		runConversations(args)
	case "show":
		runShow(args)
	case "close":
		runClose(args)
	case "source":
		runSource(args)
	case "create":
		runCreate(args)
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", cmd)
		usage()
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `Usage: helpscout <command> [flags]

Commands:
  mailboxes                        List inboxes (id, name, email)
  latest [flags]                   Latest support tickets, newest first
  conversations [flags]            List conversations with full filters
  show <id> [--json]               Show one conversation with its threads
  close <id>                       Close a ticket (reopen with --status=active)
  source <id> [thread-id]          Original email (headers + MIME) of a thread,
                                   by default the first customer thread
  create [flags]                   Start a conversation with a draft reply (not sent)

Latest flags:
  --mailbox=ID                     Filter by inbox ID (comma-separated for multiple)
  --status=all                     active|all|closed|open|pending|spam
  --limit=10                       Max conversations to show
  --json                           Print raw JSON instead of a table

Conversations flags (all of the above, plus):
  --tag=name                       Filter by tag name(s), comma-separated
  --assigned-to=ID                 Filter by assignee user ID
  --modified-since=TIMESTAMP       ISO 8601, e.g. 2026-07-01T00:00:00Z
  --query=QUERY                    Advanced search query, e.g. (subject:"refund")
  --sort=createdAt                 createdAt|modifiedAt|number|status|subject|waitingSince|...
  --order=desc                     desc|asc

Create flags:
  --mailbox=ID                     Inbox ID (required)
  --to=EMAIL                       Customer email (required)
  --subject=TEXT                   Subject (required)
  --body-file=FILE                 Reply as HTML, - for stdin (required)
  --first-name, --last-name        Customer name, used only for a new customer

Auth:
  Set HELPSCOUT_APP_ID and HELPSCOUT_APP_SECRET in the environment or in a
  .env file in the working directory (OAuth2 client credentials flow).`)
}

// --- auth ---

type tokenResponse struct {
	AccessToken string    `json:"access_token"`
	ExpiresIn   int       `json:"expires_in"`
	ExpiresAt   time.Time `json:"expires_at"` // set locally for the cache, not part of the API response
}

func tokenCachePath() (string, error) {
	dir := cacheDir
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(base, "helpscout-cli")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return filepath.Join(dir, "token.json"), nil
}

func cachedToken() string {
	path, err := tokenCachePath()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var tok tokenResponse
	if err := json.Unmarshal(data, &tok); err != nil {
		return ""
	}
	if time.Now().After(tok.ExpiresAt) {
		return ""
	}
	return tok.AccessToken
}

func clearTokenCache() {
	if path, err := tokenCachePath(); err == nil {
		_ = os.Remove(path)
	}
}

// fetchToken exchanges the app credentials for an access token (valid 2 days)
// and caches it so repeated CLI calls don't mint a new token every time —
// Help Scout asks that a new token only be created after the old one expires.
func fetchToken() (string, error) {
	id := os.Getenv("HELPSCOUT_APP_ID")
	secret := os.Getenv("HELPSCOUT_APP_SECRET")
	if id == "" || secret == "" {
		return "", fmt.Errorf("HELPSCOUT_APP_ID / HELPSCOUT_APP_SECRET not set (export them or add to .env)")
	}

	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", id)
	form.Set("client_secret", secret)

	resp, err := http.PostForm(tokenURL, form)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", &httpError{resp.StatusCode, strings.TrimSpace(string(body))}
	}

	var tok tokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return "", fmt.Errorf("parsing token response: %w", err)
	}
	tok.ExpiresAt = time.Now().Add(time.Duration(tok.ExpiresIn)*time.Second - time.Minute)
	if path, err := tokenCachePath(); err == nil {
		if data, err := json.Marshal(tok); err == nil {
			_ = os.WriteFile(path, data, 0o600)
		}
	}
	return tok.AccessToken, nil
}

// --- http ---

type httpError struct {
	Status int
	Body   string
}

func (e *httpError) Error() string {
	return fmt.Sprintf("http %d: %s", e.Status, e.Body)
}

func get(path string, query url.Values) ([]byte, error) {
	return request(http.MethodGet, path, query, nil)
}

func request(method, path string, query url.Values, payload []byte) ([]byte, error) {
	body, _, err := requestWithHeader(method, path, query, payload)
	return body, err
}

// requestWithHeader is request plus the response headers, for writes whose
// result is only in the headers (Resource-ID, Web-Location on a 201).
func requestWithHeader(method, path string, query url.Values, payload []byte) ([]byte, http.Header, error) {
	token := cachedToken()
	usedCache := token != ""
	if !usedCache {
		var err error
		token, err = fetchToken()
		if err != nil {
			return nil, nil, err
		}
	}

	body, header, status, err := doRequest(method, token, path, query, payload)
	if err != nil {
		return nil, nil, err
	}
	// A cached token can be revoked server-side before it expires; retry once fresh.
	if status == http.StatusUnauthorized && usedCache {
		clearTokenCache()
		token, err = fetchToken()
		if err != nil {
			return nil, nil, err
		}
		body, header, status, err = doRequest(method, token, path, query, payload)
		if err != nil {
			return nil, nil, err
		}
	}
	if status >= 400 {
		return nil, nil, &httpError{status, strings.TrimSpace(string(body))}
	}
	return body, header, nil
}

func doRequest(method, token, path string, query url.Values, payload []byte) ([]byte, http.Header, int, error) {
	u := apiBase + path
	if query != nil {
		u += "?" + query.Encode()
	}
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, u, reader)
	if err != nil {
		return nil, nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, 0, err
	}
	return body, resp.Header, resp.StatusCode, nil
}

// --- commands ---

func runMailboxes() {
	body, err := get("/mailboxes", nil)
	if err != nil {
		die(err)
	}
	var resp struct {
		Embedded struct {
			Mailboxes []struct {
				ID    int    `json:"id"`
				Name  string `json:"name"`
				Email string `json:"email"`
			} `json:"mailboxes"`
		} `json:"_embedded"`
	}
	if err := json.Unmarshal(body, &resp); err != nil || len(resp.Embedded.Mailboxes) == 0 {
		prettyPrint(body)
		return
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tEMAIL")
	for _, m := range resp.Embedded.Mailboxes {
		fmt.Fprintf(tw, "%d\t%s\t%s\n", m.ID, m.Name, m.Email)
	}
	tw.Flush()
}

type listFlags struct {
	fs      *flag.FlagSet
	mailbox *string
	status  *string
	limit   *int
	jsonOut *bool
}

func newListFlags(name string, defaultLimit int) listFlags {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	return listFlags{
		fs:      fs,
		mailbox: fs.String("mailbox", "", "inbox ID (comma-separated for multiple)"),
		status:  fs.String("status", "all", "active|all|closed|open|pending|spam"),
		limit:   fs.Int("limit", defaultLimit, "max conversations to show"),
		jsonOut: fs.Bool("json", false, "print raw JSON instead of a table"),
	}
}

func runLatest(args []string) {
	f := newListFlags("latest", 10)
	if err := f.fs.Parse(args); err != nil {
		die(err)
	}

	q := url.Values{}
	q.Set("status", *f.status)
	q.Set("sortField", "createdAt")
	q.Set("sortOrder", "desc")
	if *f.mailbox != "" {
		q.Set("mailbox", *f.mailbox)
	}
	listConversations(q, *f.limit, *f.jsonOut)
}

func runConversations(args []string) {
	f := newListFlags("conversations", 25)
	tag := f.fs.String("tag", "", "tag name(s), comma-separated")
	assignedTo := f.fs.String("assigned-to", "", "assignee user ID")
	modifiedSince := f.fs.String("modified-since", "", "ISO 8601 timestamp, e.g. 2026-07-01T00:00:00Z")
	query := f.fs.String("query", "", `advanced search query, e.g. (subject:"refund")`)
	sortField := f.fs.String("sort", "createdAt", "createdAt|modifiedAt|number|status|subject|waitingSince|...")
	order := f.fs.String("order", "desc", "desc|asc")
	if err := f.fs.Parse(args); err != nil {
		die(err)
	}

	q := url.Values{}
	q.Set("status", *f.status)
	q.Set("sortField", *sortField)
	q.Set("sortOrder", *order)
	if *f.mailbox != "" {
		q.Set("mailbox", *f.mailbox)
	}
	if *tag != "" {
		q.Set("tag", *tag)
	}
	if *assignedTo != "" {
		q.Set("assigned_to", *assignedTo)
	}
	if *modifiedSince != "" {
		q.Set("modifiedSince", *modifiedSince)
	}
	if *query != "" {
		q.Set("query", *query)
	}
	listConversations(q, *f.limit, *f.jsonOut)
}

func listConversations(q url.Values, limit int, jsonOut bool) {
	convs, err := fetchConversations(q, limit)
	if err != nil {
		die(err)
	}
	if jsonOut {
		out, _ := json.MarshalIndent(convs, "", "  ")
		fmt.Println(string(out))
		return
	}
	if len(convs) == 0 {
		fmt.Println("no conversations found")
		return
	}
	printConversationTable(os.Stdout, convs)
}

// fetchConversations pages through /conversations until limit rows are
// collected or pages run out. Raw messages are kept so --json loses nothing.
func fetchConversations(q url.Values, limit int) ([]json.RawMessage, error) {
	var out []json.RawMessage
	for page := 1; ; page++ {
		q.Set("page", fmt.Sprint(page))
		body, err := get("/conversations", q)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Embedded struct {
				Conversations []json.RawMessage `json:"conversations"`
			} `json:"_embedded"`
			Page struct {
				Number     int `json:"number"`
				TotalPages int `json:"totalPages"`
			} `json:"page"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, err
		}
		out = append(out, resp.Embedded.Conversations...)
		if len(out) >= limit || resp.Page.Number >= resp.Page.TotalPages || len(resp.Embedded.Conversations) == 0 {
			break
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

type conversation struct {
	ID              int       `json:"id"`
	Number          int       `json:"number"`
	Subject         string    `json:"subject"`
	Status          string    `json:"status"`
	CreatedAt       time.Time `json:"createdAt"`
	MailboxID       int       `json:"mailboxId"`
	PrimaryCustomer struct {
		First string `json:"first"`
		Last  string `json:"last"`
		Email string `json:"email"`
	} `json:"primaryCustomer"`
}

func printConversationTable(w io.Writer, raws []json.RawMessage) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NUMBER\tSTATUS\tCREATED\tCUSTOMER\tSUBJECT")
	for _, raw := range raws {
		var c conversation
		if err := json.Unmarshal(raw, &c); err != nil {
			continue
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n",
			c.Number, c.Status, c.CreatedAt.Local().Format("2006-01-02 15:04"),
			customerLabel(c), truncate(c.Subject, 60))
	}
	tw.Flush()
}

func customerLabel(c conversation) string {
	name := strings.TrimSpace(c.PrimaryCustomer.First + " " + c.PrimaryCustomer.Last)
	if name != "" {
		return name
	}
	return c.PrimaryCustomer.Email
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// parseInterspersed parses flags placed before or after the positional
// arguments and returns the positionals. Go's flag package stops at the first
// positional, so without this "close 123 --status=active" silently ignored
// --status and closed the ticket.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func runShow(args []string) {
	fs := flag.NewFlagSet("show", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "print raw JSON instead of rendered text")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		die(err)
	}
	if len(pos) == 0 {
		die(fmt.Errorf("usage: helpscout show <conversation-id>"))
	}
	id := pos[0]

	body, err := get("/conversations/"+id, url.Values{"embed": {"threads"}})
	if err != nil {
		die(err)
	}
	if *jsonOut {
		prettyPrint(body)
		return
	}

	var conv struct {
		conversation
		Preview  string `json:"preview"`
		Embedded struct {
			Threads []thread `json:"threads"`
		} `json:"_embedded"`
	}
	if err := json.Unmarshal(body, &conv); err != nil {
		prettyPrint(body)
		return
	}

	fmt.Printf("#%d  %s\n", conv.Number, conv.Subject)
	fmt.Printf("status: %s  customer: %s  created: %s\n\n",
		conv.Status, customerLabel(conv.conversation), conv.CreatedAt.Local().Format("2006-01-02 15:04"))

	threads := conv.Embedded.Threads
	sort.Slice(threads, func(i, j int) bool { return threads[i].CreatedAt.Before(threads[j].CreatedAt) })
	for _, t := range threads {
		body := stripHTML(t.Body)
		if body == "" {
			continue
		}
		fmt.Printf("--- %s | %s | %s ---\n%s\n\n",
			t.Type, authorLabel(t), t.CreatedAt.Local().Format("2006-01-02 15:04"), body)
	}
}

func runClose(args []string) {
	fs := flag.NewFlagSet("close", flag.ExitOnError)
	status := fs.String("status", "closed", "target status: closed|active|open|pending|spam")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		die(err)
	}
	if len(pos) == 0 {
		die(fmt.Errorf("usage: helpscout close <conversation-id> [--status=closed]"))
	}
	id := pos[0]

	payload, _ := json.Marshal(map[string]string{
		"op":    "replace",
		"path":  "/status",
		"value": *status,
	})
	if _, err := request(http.MethodPatch, "/conversations/"+id, nil, payload); err != nil {
		die(err)
	}
	fmt.Printf("conversation %s → %s\n", id, *status)
}

// runSource prints a thread's original email as received (RFC 822 headers and
// MIME body). The JSON API leaves out the headers that tell a real sender from
// a spoofed one (Authentication-Results, Received-SPF, Reply-To) and the
// List-Unsubscribe ones. Read-only.
func runSource(args []string) {
	fs := flag.NewFlagSet("source", flag.ExitOnError)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		die(err)
	}
	if len(pos) == 0 {
		die(fmt.Errorf("usage: helpscout source <conversation-id> [thread-id]"))
	}
	threadID := ""
	if len(pos) > 1 {
		threadID = pos[1]
	}
	src, err := fetchSource(pos[0], threadID)
	if err != nil {
		die(err)
	}
	fmt.Print(src)
}

// fetchSource returns the original email of a thread. An empty threadID means
// the conversation's first customer thread (the email that opened it).
func fetchSource(convID, threadID string) (string, error) {
	if threadID == "" {
		body, err := get("/conversations/"+convID, url.Values{"embed": {"threads"}})
		if err != nil {
			return "", err
		}
		var conv struct {
			Embedded struct {
				Threads []thread `json:"threads"`
			} `json:"_embedded"`
		}
		if err := json.Unmarshal(body, &conv); err != nil {
			return "", err
		}
		threads := conv.Embedded.Threads
		sort.Slice(threads, func(i, j int) bool { return threads[i].CreatedAt.Before(threads[j].CreatedAt) })
		for _, t := range threads {
			if t.Type == "customer" {
				threadID = fmt.Sprint(t.ID)
				break
			}
		}
		if threadID == "" {
			return "", fmt.Errorf("conversation %s has no customer thread", convID)
		}
	}
	body, err := get("/conversations/"+convID+"/threads/"+threadID+"/original-source", nil)
	if err != nil {
		return "", err
	}
	var resp struct {
		Original string `json:"original"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("parsing original source: %w", err)
	}
	return resp.Original, nil
}

// runCreate starts a conversation whose only thread is a draft reply, so
// nothing is emailed until someone reviews it and clicks Send in Help Scout.
func runCreate(args []string) {
	fs := flag.NewFlagSet("create", flag.ExitOnError)
	mailbox := fs.Int("mailbox", 0, "inbox ID (see `helpscout mailboxes`)")
	to := fs.String("to", "", "customer email")
	firstName := fs.String("first-name", "", "customer first name (used only for a new customer)")
	lastName := fs.String("last-name", "", "customer last name (used only for a new customer)")
	subject := fs.String("subject", "", "conversation subject")
	bodyFile := fs.String("body-file", "", "file with the reply as HTML, - for stdin")
	if err := fs.Parse(args); err != nil {
		die(err)
	}
	if *mailbox == 0 || *to == "" || *subject == "" || *bodyFile == "" {
		die(fmt.Errorf("usage: helpscout create --mailbox=ID --to=EMAIL --subject=TEXT --body-file=FILE [--first-name --last-name]"))
	}

	var text []byte
	var err error
	if *bodyFile == "-" {
		text, err = io.ReadAll(os.Stdin)
	} else {
		text, err = os.ReadFile(*bodyFile)
	}
	if err != nil {
		die(err)
	}

	c := draftCustomer{Email: *to, FirstName: *firstName, LastName: *lastName}
	id, webURL, err := createDraft(*mailbox, c, *subject, strings.TrimSpace(string(text)))
	if err != nil {
		die(err)
	}
	fmt.Printf("draft conversation %s created (not sent): %s\n", id, webURL)
}

type draftCustomer struct {
	Email     string `json:"email"`
	FirstName string `json:"firstName,omitempty"`
	LastName  string `json:"lastName,omitempty"`
}

// createDraft POSTs a new email conversation with one draft reply thread and
// returns the conversation id and its Help Scout URL from the 201 headers.
func createDraft(mailbox int, c draftCustomer, subject, text string) (id, webURL string, err error) {
	payload, err := json.Marshal(map[string]any{
		"subject":   subject,
		"type":      "email",
		"mailboxId": mailbox,
		"status":    "active",
		"customer":  c,
		"threads": []map[string]any{{
			"type":     "reply",
			"customer": c,
			"text":     text,
			"draft":    true,
		}},
	})
	if err != nil {
		return "", "", err
	}
	_, header, err := requestWithHeader(http.MethodPost, "/conversations", nil, payload)
	if err != nil {
		return "", "", err
	}
	return header.Get("Resource-ID"), header.Get("Web-Location"), nil
}

type thread struct {
	ID        int       `json:"id"`
	Type      string    `json:"type"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"createdAt"`
	CreatedBy struct {
		First string `json:"first"`
		Last  string `json:"last"`
		Email string `json:"email"`
	} `json:"createdBy"`
}

func authorLabel(t thread) string {
	name := strings.TrimSpace(t.CreatedBy.First + " " + t.CreatedBy.Last)
	if name != "" {
		return name
	}
	if t.CreatedBy.Email != "" {
		return t.CreatedBy.Email
	}
	return "unknown"
}

var (
	breakRe   = regexp.MustCompile(`(?i)<br\s*/?>|</p>|</div>|</li>|</tr>`)
	tagRe     = regexp.MustCompile(`<[^>]*>`)
	newlineRe = regexp.MustCompile(`\n{3,}`)
)

func stripHTML(s string) string {
	s = breakRe.ReplaceAllString(s, "\n")
	s = tagRe.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = newlineRe.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

// --- output ---

func prettyPrint(body []byte) {
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		fmt.Println(string(body))
		return
	}
	out, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(out))
}

func die(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
