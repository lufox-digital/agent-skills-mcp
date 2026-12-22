package sync

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	gosync "sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lufox-digital/agent-skills-mcp/internal/config"
	"github.com/lufox-digital/agent-skills-mcp/internal/store"
)

const (
	gitlabArchiveURL = "https://git.example.com/api/v4/projects/platform%2Fskills/repository/archive.tar.gz?sha=main"
	githubArchiveURL = "https://api.github.com/repos/org/skills/tarball/main"
)

// fakeForge answers archive downloads from memory and records every request.
type fakeForge struct {
	mu       gosync.Mutex
	archives map[string][]byte
	requests []*http.Request
	gate     chan struct{} // when set, each request waits for one receive
}

func (f *fakeForge) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	body, ok := f.archives[req.URL.String()]
	f.mu.Unlock()

	if f.gate != nil {
		<-f.gate
	}

	status := http.StatusOK
	if !ok {
		status = http.StatusNotFound
	}

	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewReader(body)),
		Request:    req,
	}, nil
}

func (f *fakeForge) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.requests)
}

func (f *fakeForge) request(t *testing.T, url string) *http.Request {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, r := range f.requests {
		if r.URL.String() == url {
			return r
		}
	}
	t.Fatalf("no request to %s", url)

	return nil
}

func newTestSyncer(forge *fakeForge, mps ...config.MarketplaceConfig) (*Syncer, *store.Store) {
	st := store.New()
	s := New(config.Config{
		Marketplaces:    mps,
		AllowedHosts:    map[string]struct{}{"github.com": {}, "codeload.github.com": {}, "git.example.com": {}},
		SyncInterval:    time.Minute,
		SyncConcurrency: 2,
		MaxArchiveBytes: 1 << 20,
		MaxFileBytes:    64 << 10,
	}, st, slog.New(slog.DiscardHandler))
	s.client.Transport = forge

	return s, st
}

func gitlabMarketplace() config.MarketplaceConfig {
	return config.MarketplaceConfig{
		ID: "internal", Platform: "gitlab", Host: "git.example.com", Repo: "platform/skills", Ref: "main", Token: "lab-test", Priority: 100,
	}
}

func githubMarketplace() config.MarketplaceConfig {
	return config.MarketplaceConfig{
		ID: "public", Platform: "github", Host: "github.com", Repo: "org/skills", Ref: "main", Token: "hub-test", Priority: 10,
	}
}

func skillMD(name string) string {
	return "---\nname: " + name + "\ndescription: about " + name + "\n---\n# Body\n"
}

type tarEntry struct {
	name    string
	content string
	symlink string
}

func tarGz(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.content)), Typeflag: tar.TypeReg}
		if e.symlink != "" {
			hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, e.symlink
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// repoArchive builds a forge-style archive with one top-level directory.
func repoArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()

	entries := make([]tarEntry, 0, len(files))
	for name, content := range files {
		entries = append(entries, tarEntry{name: "repo-main/" + name, content: content})
	}

	return tarGz(t, entries...)
}

func skillIDs(st *store.Store) []string {
	var ids []string
	for _, sk := range st.List("", "") {
		ids = append(ids, sk.ID)
	}
	slices.Sort(ids)

	return ids
}

func TestSyncOnceResolvesManifestSources(t *testing.T) {
	const remoteURL = "https://api.github.com/repos/org/remote/tarball/v1"

	forge := &fakeForge{archives: map[string][]byte{
		gitlabArchiveURL: repoArchive(t, map[string]string{
			".claude-plugin/marketplace.json": `{"plugins":[
				{"name":"local","category":"development","source":"./skills/local"},
				{"name":"remote","source":{"source":"github","repo":"org/remote","ref":"v1"}},
				{"name":"foreign","source":{"source":"url","url":"https://evil.example.net/a/b.git"}},
				{"name":"broken","source":null}
			]}`,
			"skills/local/SKILL.md":            skillMD("local"),
			"skills/local/references/guide.md": "guide",
			"skills/unlisted/SKILL.md":         skillMD("unlisted"),
		}),
		remoteURL: repoArchive(t, map[string]string{"SKILL.md": skillMD("remote")}),
	}}
	s, st := newTestSyncer(forge, gitlabMarketplace())

	s.SyncOnce(t.Context())

	if got, want := skillIDs(st), []string{"internal/local", "internal/remote"}; !slices.Equal(got, want) {
		t.Fatalf("skills = %v, want %v", got, want)
	}
	if got, ok := st.GetFile("internal/local", "references/guide.md"); !ok || got != "guide" {
		t.Fatalf("supporting file = %q, %v", got, ok)
	}

	errs := strings.Join(st.Stats().Errors, "\n")
	if len(st.Stats().Errors) != 2 ||
		!strings.Contains(errs, `disallowed git host "evil.example.net"`) ||
		!strings.Contains(errs, "internal/broken: empty plugin source") {
		t.Fatalf("errors = %v", st.Stats().Errors)
	}

	if n := forge.count(); n != 2 {
		t.Fatalf("requests = %d, want 2 (none to the disallowed host)", n)
	}
	if got := forge.request(t, gitlabArchiveURL).Header.Get("PRIVATE-TOKEN"); got != "lab-test" {
		t.Fatalf("GitLab PRIVATE-TOKEN = %q", got)
	}
	remote := forge.request(t, remoteURL).Header
	if remote.Get("PRIVATE-TOKEN") != "" || remote.Get("Authorization") != "" {
		t.Fatalf("GitLab credentials sent to GitHub: %v", remote)
	}
}

func TestSyncOnceIndexesRepositoryWithoutManifest(t *testing.T) {
	forge := &fakeForge{archives: map[string][]byte{
		githubArchiveURL: repoArchive(t, map[string]string{"skills/direct/SKILL.md": "# No frontmatter"}),
	}}
	s, st := newTestSyncer(forge, githubMarketplace())

	s.SyncOnce(t.Context())

	if got, want := skillIDs(st), []string{"public/direct"}; !slices.Equal(got, want) {
		t.Fatalf("skills = %v, want %v", got, want)
	}
	if got := forge.request(t, githubArchiveURL).Header.Get("Authorization"); got != "Bearer hub-test" {
		t.Fatalf("Authorization = %q", got)
	}
}

func TestSyncOnceReportsUnusableMarketplaces(t *testing.T) {
	cases := []struct {
		name    string
		archive map[string]string
		wantErr string
	}{
		{"download fails", nil, "HTTP 404"},
		{"nothing to index", map[string]string{"README.md": "x"}, "no marketplace.json or SKILL.md found"},
		{"invalid manifest", map[string]string{".agents/plugins/marketplace.json": "{"}, "invalid marketplace.json"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forge := &fakeForge{archives: map[string][]byte{}}
			if tc.archive != nil {
				forge.archives[githubArchiveURL] = repoArchive(t, tc.archive)
			}
			s, st := newTestSyncer(forge, githubMarketplace())

			s.SyncOnce(t.Context())

			errs := st.Stats().Errors
			if len(errs) != 1 || !strings.Contains(errs[0], tc.wantErr) {
				t.Fatalf("errors = %v, want one containing %q", errs, tc.wantErr)
			}
		})
	}
}

func TestSyncOnceKeepsSnapshotWhenAllDownloadsFail(t *testing.T) {
	forge := &fakeForge{archives: map[string][]byte{
		githubArchiveURL: repoArchive(t, map[string]string{"SKILL.md": skillMD("kept")}),
	}}
	s, st := newTestSyncer(forge, githubMarketplace())
	s.SyncOnce(t.Context())

	delete(forge.archives, githubArchiveURL)
	s.SyncOnce(t.Context())

	if n := forge.count(); n != 2 {
		t.Fatalf("requests = %d, want 2", n)
	}
	if got, want := skillIDs(st), []string{"public/kept"}; !slices.Equal(got, want) {
		t.Fatalf("skills = %v, want %v", got, want)
	}
}

func TestTriggerAsyncCoalescesConcurrentTriggers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		forge := &fakeForge{gate: make(chan struct{})}
		s, _ := newTestSyncer(forge, githubMarketplace())

		for range 4 {
			s.TriggerAsync(t.Context(), "test")
		}
		synctest.Wait()
		if n := forge.count(); n != 1 {
			t.Fatalf("requests while the first sync runs = %d, want 1", n)
		}

		close(forge.gate)
		synctest.Wait()
		if n := forge.count(); n != 2 {
			t.Fatalf("requests after release = %d, want 2 (one follow-up for three triggers)", n)
		}

		s.TriggerAsync(t.Context(), "test")
		synctest.Wait()
		if n := forge.count(); n != 3 {
			t.Fatalf("requests after an idle trigger = %d, want 3", n)
		}
	})
}

func TestRunPeriodicStopsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		forge := &fakeForge{}
		s, _ := newTestSyncer(forge, githubMarketplace())
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		go s.RunPeriodic(ctx)

		time.Sleep(2*time.Minute + 30*time.Second)
		synctest.Wait()
		if n := forge.count(); n != 2 {
			t.Fatalf("requests after 2.5 intervals = %d, want 2", n)
		}

		cancel()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if n := forge.count(); n != 2 {
			t.Fatalf("requests after cancel = %d, want 2", n)
		}
	})
}

func TestCheckRedirect(t *testing.T) {
	cases := []struct {
		name      string
		target    string
		hops      int
		wantErr   string
		wantToken bool
	}{
		{"same host keeps credentials", "https://git.example.com/b", 1, "", true},
		{"other allowed host drops credentials", "https://codeload.github.com/b", 1, "", false},
		{"disallowed host", "https://evil.example.net/b", 1, "disallowed host", true},
		{"non-https", "http://git.example.com/b", 1, "non-https", true},
		{"too many hops", "https://git.example.com/b", 5, "5 redirects", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestSyncer(&fakeForge{})
			origin, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://git.example.com/a", http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			next, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.target, http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			next.Header.Set("Authorization", "Bearer hub-test")
			next.Header.Set("PRIVATE-TOKEN", "lab-test")

			err = s.client.CheckRedirect(next, slices.Repeat([]*http.Request{origin}, tc.hops))
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error = %v, want one containing %q", err, tc.wantErr)
			}

			for _, h := range []string{"Authorization", "PRIVATE-TOKEN"} {
				if got := next.Header.Get(h) != ""; got != tc.wantToken {
					t.Errorf("%s present = %v, want %v", h, got, tc.wantToken)
				}
			}
		})
	}
}

func TestUnpackTarGzFiltersEntries(t *testing.T) {
	archive := tarGz(t,
		tarEntry{name: "repo/keep.md", content: "ok"},
		tarEntry{name: "repo/large.md", content: strings.Repeat("x", 101)},
		tarEntry{name: "repo/binary.dat", content: "\xff\xfe"},
		tarEntry{name: "repo/node_modules/dep.js", content: "x"},
		tarEntry{name: "repo/link.md", symlink: "/etc/passwd"},
		tarEntry{name: "top-level.md", content: "x"},
	)

	files, err := UnpackTarGz(bytes.NewReader(archive), 1<<20, 100)
	if err != nil {
		t.Fatalf("UnpackTarGz: %v", err)
	}
	if len(files) != 1 || files["keep.md"] != "ok" {
		t.Fatalf("files = %v, want only keep.md", files)
	}
}

func TestUnpackTarGzRejectsBadArchives(t *testing.T) {
	if _, err := UnpackTarGz(strings.NewReader("not gzip"), 1<<20, 100); err == nil {
		t.Error("expected an error for a non-gzip body")
	}

	// Compresses to far less than the 1000-byte archive limit, unpacks to more than twice of it.
	bomb := repoArchive(t, map[string]string{
		"a.md": strings.Repeat("a", 900),
		"b.md": strings.Repeat("b", 900),
		"c.md": strings.Repeat("c", 900),
	})
	if len(bomb) > 1000 {
		t.Fatalf("test archive has %d bytes, must stay within the 1000-byte limit", len(bomb))
	}
	if _, err := UnpackTarGz(bytes.NewReader(bomb), 1000, 1000); err == nil || !strings.Contains(err.Error(), "uncompressed safety limit") {
		t.Errorf("error = %v, want the uncompressed safety limit", err)
	}
}

func TestResolveSourceObjectFallbackAndErrors(t *testing.T) {
	got, err := ResolveSource(json.RawMessage(`{"repo":"grp/skill.git","ref":"v2"}`), "gitlab", "git.example.com", "grp/mp")
	want := ResolvedSource{
		Kind: "gitlab", Host: "git.example.com", Repo: "grp/skill", Ref: "v2", RepoURL: "https://git.example.com/grp/skill",
	}
	if err != nil || got != want {
		t.Fatalf("source without type = %+v, %v; want %+v", got, err, want)
	}

	for _, raw := range []string{
		"", "null", "[]", `{"source":"github"}`, `{"source":"npm"}`, `{"source":"url","url":"https://git.example.com/"}`,
	} {
		if _, err := ResolveSource(json.RawMessage(raw), "gitlab", "git.example.com", "grp/mp"); err == nil {
			t.Errorf("ResolveSource(%q) succeeded, want an error", raw)
		}
	}
}
