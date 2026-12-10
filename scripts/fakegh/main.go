// Command fakegh is a tiny fake of the GitHub commit-status API for scripts/hub-e2e.sh. It needs no token and never
// talks to GitHub. Point idem at it with IDEM_GITHUB_API.
//
// It keeps every status it takes and lists them back, newest first, so the poster's "nothing changed" rule works. For
// a repo given as owner/name=<bare git dir> it answers 422 for a commit the bare repo does not hold yet, as GitHub
// does. It appends one JSON line per status post to the log file, which the script reads.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type status struct {
	ID          int64     `json:"id"`
	Context     string    `json:"context"`
	State       string    `json:"state"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	Creator     creator   `json:"creator"`
	repo, sha   string
}

type creator struct {
	Login string `json:"login"`
}

// logLine is what the script greps: the sha and the state sit next to each other, in this order.
type logLine struct {
	At          string `json:"at"`
	Repo        string `json:"repo"`
	Sha         string `json:"sha"`
	State       string `json:"state"`
	Context     string `json:"context"`
	Description string `json:"description"`
	Answer      int    `json:"answer"`
}

type server struct {
	mu    sync.Mutex
	repos map[string]string // owner/name -> bare git dir
	all   []status
	next  int64
	log   *os.File
}

func main() {
	addr := flag.String("addr", "127.0.0.1:0", "address to listen on (loopback only)")
	portFile := flag.String("addr-file", "", "write the base URL here once listening")
	logPath := flag.String("log", "", "append one JSON line per status post here")
	flag.Parse()
	s := &server{repos: map[string]string{}, next: 100}
	for _, a := range flag.Args() {
		name, dir, ok := strings.Cut(a, "=")
		if !ok {
			fmt.Fprintf(os.Stderr, "fakegh: want owner/name=<bare dir>, got %q\n", a)
			os.Exit(2)
		}
		s.repos[name] = dir
	}
	var err error
	if s.log, err = os.OpenFile(*logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "fakegh:", err)
		os.Exit(1)
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakegh:", err)
		os.Exit(1)
	}
	if *portFile != "" {
		if err := os.WriteFile(*portFile, []byte("http://"+ln.Addr().String()), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "fakegh:", err)
			os.Exit(1)
		}
	}
	_ = http.Serve(ln, http.HandlerFunc(s.handle))
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func notFound(w http.ResponseWriter) { reply(w, 404, map[string]string{"message": "Not Found"}) }

// has reports whether the repo's bare dir holds the commit. A repo with no bare dir holds every commit.
func (s *server) has(repo, sha string) bool {
	dir, ok := s.repos[repo]
	return !ok || exec.Command("git", "-C", dir, "cat-file", "-e", sha+"^{commit}").Run() == nil
}

func (s *server) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/user" {
		reply(w, 200, creator{Login: "alpha-bot"})
		return
	}
	p := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // repos, owner, name, ...
	if len(p) < 5 || p[0] != "repos" {
		notFound(w)
		return
	}
	repo := p[1] + "/" + p[2]
	switch {
	case r.Method == http.MethodPost && len(p) == 5 && p[3] == "statuses":
		s.post(w, r, repo, p[4])
	case r.Method == http.MethodGet && len(p) == 6 && p[3] == "commits" && p[5] == "statuses":
		s.list(w, r, repo, p[4])
	case r.Method == http.MethodGet && len(p) == 6 && p[3] == "git" && p[4] == "commits":
		s.commit(w, repo, p[5])
	case strings.HasSuffix(r.URL.Path, "/pulls"):
		reply(w, 200, []any{})
	case strings.Contains(r.URL.Path, "/actions/runs"):
		reply(w, 200, map[string]any{"total_count": 0, "workflow_runs": []any{}})
	default:
		notFound(w)
	}
}

func (s *server) post(w http.ResponseWriter, r *http.Request, repo, sha string) {
	var body struct{ State, Description, Context string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	l := logLine{At: time.Now().Format(time.RFC3339Nano), Repo: repo, Sha: sha, State: body.State, Context: body.Context,
		Description: body.Description, Answer: 201}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.has(repo, sha) {
		l.Answer = 422
		s.write(l)
		reply(w, 422, map[string]string{"message": "No commit found for SHA: " + sha})
		return
	}
	s.next++
	st := status{ID: s.next, Context: body.Context, State: body.State, Description: body.Description,
		CreatedAt: time.Now().UTC(), Creator: creator{Login: "alpha-bot"}, repo: repo, sha: sha}
	s.all = append(s.all, st)
	s.write(l)
	reply(w, 201, map[string]int64{"id": st.ID})
}

func (s *server) write(l logLine) {
	b, _ := json.Marshal(l)
	fmt.Fprintf(s.log, "%s\n", b)
}

func (s *server) list(w http.ResponseWriter, r *http.Request, repo, sha string) {
	out := []status{}
	if pg := r.URL.Query().Get("page"); pg == "" || pg == "1" {
		s.mu.Lock()
		for i := len(s.all) - 1; i >= 0; i-- {
			if s.all[i].repo == repo && s.all[i].sha == sha {
				out = append(out, s.all[i])
			}
		}
		s.mu.Unlock()
	}
	reply(w, 200, out)
}

func (s *server) commit(w http.ResponseWriter, repo, sha string) {
	dir, ok := s.repos[repo]
	if !ok || !s.has(repo, sha) {
		notFound(w)
		return
	}
	tree, err := exec.Command("git", "-C", dir, "rev-parse", sha+"^{tree}").Output()
	if err != nil {
		notFound(w)
		return
	}
	reply(w, 200, map[string]any{"tree": map[string]string{"sha": strings.TrimSpace(string(tree))}})
}
