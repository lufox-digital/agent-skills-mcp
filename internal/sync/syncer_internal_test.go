package sync

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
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
	statuses map[string]int // overrides 200 for a known and 404 for an unknown archive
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
	if override, ok := f.statuses[req.URL.String()]; ok {
		status = override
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
	const remoteURL = "https://github.com/org/remote/archive/v1.tar.gz"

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

func TestSyncOnceRetainsSkillsOfFailedSources(t *testing.T) {
	const pluginURL = "https://api.github.com/repos/org/remote/tarball"

	cases := []struct {
		name    string
		failURL string
		status  int
		want    []string
	}{
		{"plugin rate limited", pluginURL, http.StatusForbidden, []string{"internal/lab", "public/local", "public/remote"}},
		{"plugin gone", pluginURL, http.StatusNotFound, []string{"internal/lab", "public/local"}},
		{"marketplace unavailable", githubArchiveURL, http.StatusBadGateway, []string{"internal/lab", "public/local", "public/remote"}},
		{"marketplace gone", githubArchiveURL, http.StatusNotFound, []string{"internal/lab"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				forge := &fakeForge{statuses: map[string]int{}, archives: map[string][]byte{
					githubArchiveURL: repoArchive(t, map[string]string{
						".claude-plugin/marketplace.json": `{"plugins":[
							{"name":"local","source":"./local"},
							{"name":"remote","source":{"source":"github","repo":"org/remote"}}
						]}`,
						"local/SKILL.md": skillMD("local"),
					}),
					pluginURL:        repoArchive(t, map[string]string{"SKILL.md": skillMD("remote")}),
					gitlabArchiveURL: repoArchive(t, map[string]string{"SKILL.md": skillMD("lab")}),
				}}
				s, st := newTestSyncer(forge, githubMarketplace(), gitlabMarketplace())
				s.SyncOnce(t.Context())
				first := st.Stats()
				if len(first.Errors) != 0 || first.TotalSkills != 3 {
					t.Fatalf("first sync = %+v", first)
				}

				time.Sleep(time.Minute)
				forge.statuses[tc.failURL] = tc.status
				s.SyncOnce(t.Context())

				if got := skillIDs(st); !slices.Equal(got, tc.want) {
					t.Fatalf("skills = %v, want %v", got, tc.want)
				}
				stats := st.Stats()
				if len(stats.Errors) != 1 || stats.TotalSkills != len(tc.want) || !stats.LastSyncAt.After(first.LastSyncAt) {
					t.Fatalf("stats = %+v", stats)
				}
			})
		})
	}
}

func TestSyncOnceRetainsOnlyListedPlugins(t *testing.T) {
	const (
		apiURL  = "https://api.github.com/repos/org/"
		pluginA = `{"name":"a","source":{"source":"github","repo":"org/a"}}`
		pluginB = `{"name":"b","source":{"source":"github","repo":"org/b"}}`
	)

	cases := []struct {
		name     string
		manifest string
		want     []string
	}{
		{"delisted plugin", pluginA, []string{"public/a"}},
		{"delisted plugin beside a fresh one", `{"name":"new","source":"./new"},` + pluginA, []string{"public/a", "public/new"}},
		{"changed repository", `{"name":"a","source":{"source":"github","repo":"org/moved"}},` + pluginB, []string{"public/b"}},
		{"changed to a disallowed host", `{"name":"a","source":{"source":"url","url":"https://evil.example.net/org/a"}},` + pluginB, []string{"public/b"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manifest := func(plugins string) []byte {
					return repoArchive(t, map[string]string{
						".claude-plugin/marketplace.json": `{"plugins":[` + plugins + `]}`,
						"new/SKILL.md":                    skillMD("new"),
					})
				}
				forge := &fakeForge{statuses: map[string]int{}, archives: map[string][]byte{
					githubArchiveURL:     manifest(pluginA + "," + pluginB),
					apiURL + "a/tarball": repoArchive(t, map[string]string{"SKILL.md": skillMD("a")}),
					apiURL + "b/tarball": repoArchive(t, map[string]string{"SKILL.md": skillMD("b")}),
				}}
				s, st := newTestSyncer(forge, githubMarketplace())
				s.SyncOnce(t.Context())
				first := st.Stats()

				time.Sleep(time.Minute)
				forge.archives[githubArchiveURL] = manifest(tc.manifest)
				for _, repo := range []string{"a", "b", "moved"} {
					forge.statuses[apiURL+repo+"/tarball"] = http.StatusForbidden
				}
				s.SyncOnce(t.Context())

				if got := skillIDs(st); !slices.Equal(got, tc.want) {
					t.Fatalf("skills = %v, want %v", got, tc.want)
				}
				stats := st.Stats()
				fresh := slices.Contains(tc.want, "public/new")
				if stats.TotalSkills != len(tc.want) || stats.BySource["public"] != len(tc.want) || stats.LastSyncAt.After(first.LastSyncAt) != fresh {
					t.Fatalf("stats = %+v, first sync at %s", stats, first.LastSyncAt)
				}
			})
		})
	}
}

func TestSyncOnceDropsGoneMarketplaceWhileAnotherFails(t *testing.T) {
	forge := &fakeForge{statuses: map[string]int{}, archives: map[string][]byte{
		githubArchiveURL: repoArchive(t, map[string]string{"SKILL.md": skillMD("pub")}),
		gitlabArchiveURL: repoArchive(t, map[string]string{"SKILL.md": skillMD("lab")}),
	}}
	s, st := newTestSyncer(forge, githubMarketplace(), gitlabMarketplace())
	s.SyncOnce(t.Context())

	forge.statuses[githubArchiveURL] = http.StatusNotFound
	forge.statuses[gitlabArchiveURL] = http.StatusBadGateway
	s.SyncOnce(t.Context())

	if got, want := skillIDs(st), []string{"internal/lab"}; !slices.Equal(got, want) {
		t.Fatalf("skills = %v, want %v", got, want)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestSyncErrorsOmitRedirectURL(t *testing.T) {
	s, st := newTestSyncer(&fakeForge{}, githubMarketplace())
	s.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "codeload.github.com" {
			return nil, errors.New("connection reset")
		}

		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": {"https://codeload.github.com/org/skills?token=temporary"}},
			Body:       http.NoBody,
			Request:    req,
		}, nil
	})

	s.SyncOnce(t.Context())

	errs := st.Stats().Errors
	if len(errs) != 1 || !strings.Contains(errs[0], "connection reset") || strings.Contains(errs[0], "temporary") {
		t.Fatalf("errors = %v, want the cause without the redirect URL", errs)
	}
}

func TestBuildArchiveURL(t *testing.T) {
	cases := []struct {
		platform, ref string
		authenticated bool
		want          string
	}{
		{"github", "", true, "https://api.github.com/repos/o/r/tarball"},
		{"github", "a/b", true, "https://api.github.com/repos/o/r/tarball/a%2Fb"},
		{"github", "", false, "https://github.com/o/r/archive/HEAD.tar.gz"},
		{"github", "v1", false, "https://github.com/o/r/archive/v1.tar.gz"},
		{"gitlab", "", false, "https://git.example.com/api/v4/projects/o%2Fr/repository/archive.tar.gz"},
	}

	for _, tc := range cases {
		if got, err := buildArchiveURL(tc.platform, "git.example.com", "o/r", tc.ref, tc.authenticated); err != nil || got != tc.want {
			t.Errorf("%s ref %q authenticated %v = %q, %v; want %q", tc.platform, tc.ref, tc.authenticated, got, err, tc.want)
		}
	}

	if _, err := buildArchiveURL("svn", "git.example.com", "o/r", "", false); err == nil {
		t.Error("expected an error for an unknown platform")
	}
}

func TestSyncOnceReportsErrorsWithoutAdvancingLastSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		forge := &fakeForge{statuses: map[string]int{}, archives: map[string][]byte{
			githubArchiveURL: repoArchive(t, map[string]string{"SKILL.md": skillMD("kept")}),
		}}
		s, st := newTestSyncer(forge, githubMarketplace())
		s.SyncOnce(t.Context())
		first := st.Stats()

		time.Sleep(time.Minute)
		forge.statuses[githubArchiveURL] = http.StatusBadGateway
		s.SyncOnce(t.Context())

		stats := st.Stats()
		if !stats.LastSyncAt.Equal(first.LastSyncAt) || stats.TotalSkills != 1 || len(stats.Errors) != 1 {
			t.Fatalf("stats = %+v, want the first LastSyncAt %s, one skill and one error", stats, first.LastSyncAt)
		}
	})
}

func TestSyncOnceFirstPluginWinsOnDuplicateSkill(t *testing.T) {
	forge := &fakeForge{archives: map[string][]byte{
		githubArchiveURL: repoArchive(t, map[string]string{
			".claude-plugin/marketplace.json": `{"plugins":[{"name":"first","source":"./a"},{"name":"second","source":"./b"}]}`,
			"a/SKILL.md":                      skillMD("same"),
			"b/SKILL.md":                      skillMD("same"),
		}),
	}}

	for range 20 {
		s, st := newTestSyncer(forge, githubMarketplace())
		s.SyncOnce(t.Context())

		all := st.List("", "")
		sk, ok := st.Get("public/same")
		if len(all) != 1 || !ok || sk.Package != "first" {
			t.Fatalf("skills = %+v, Get = %+v; want one skill from package first", all, sk)
		}
	}
}

func TestSyncOnceUsesOnlyTheTokenOfTheListingMarketplace(t *testing.T) {
	const (
		pluginURL  = "https://git.example.com/api/v4/projects/team%2Fskill/repository/archive.tar.gz"
		pluginJSON = `{"plugins":[{"name":"team","source":{"source":"url","url":"https://git.example.com/team/skill.git"}}]}`
	)

	cases := []struct {
		name       string
		listingURL string
		want       string
	}{
		{"listed by the GitLab marketplace", gitlabArchiveURL, "lab-test"},
		{"listed by the public GitHub marketplace", githubArchiveURL, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forge := &fakeForge{archives: map[string][]byte{
				gitlabArchiveURL: repoArchive(t, map[string]string{"SKILL.md": skillMD("lab")}),
				githubArchiveURL: repoArchive(t, map[string]string{"SKILL.md": skillMD("pub")}),
				pluginURL:        repoArchive(t, map[string]string{"SKILL.md": skillMD("team")}),
			}}
			forge.archives[tc.listingURL] = repoArchive(t, map[string]string{".claude-plugin/marketplace.json": pluginJSON})
			s, _ := newTestSyncer(forge, gitlabMarketplace(), githubMarketplace())

			s.SyncOnce(t.Context())

			if got := forge.request(t, pluginURL).Header.Get("PRIVATE-TOKEN"); got != tc.want {
				t.Fatalf("PRIVATE-TOKEN = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTokenForMatchesPlatformAndHost(t *testing.T) {
	owner := gitlabMarketplace()

	for _, tc := range []struct{ platform, host, want string }{
		{"gitlab", "GIT.example.com", "lab-test"},
		{"gitlab", "other.example.com", ""},
		{"github", "github.com", ""},
	} {
		if got := tokenFor(tc.platform, tc.host, owner); got != tc.want {
			t.Errorf("%s on %s: token = %q, want %q", tc.platform, tc.host, got, tc.want)
		}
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

func TestUnpackTarGzLimitsSkippedEntries(t *testing.T) {
	const maxArchive = 2000

	pack := func(size int) []byte {
		b := tarGz(t,
			tarEntry{name: "repo/skipped.bin", content: strings.Repeat("\x00", size)},
			tarEntry{name: "repo/keep.md", content: "ok"},
		)
		if len(b) > maxArchive {
			t.Fatalf("test archive has %d bytes, must stay within %d", len(b), maxArchive)
		}

		return b
	}

	if _, err := UnpackTarGz(bytes.NewReader(pack(maxArchive*maxExpansion)), maxArchive, 100); !errors.Is(err, errArchiveExpanded) {
		t.Errorf("error = %v, want %v", err, errArchiveExpanded)
	}

	files, err := UnpackTarGz(bytes.NewReader(pack(maxArchive*maxExpansion/2)), maxArchive, 100)
	if err != nil || files["keep.md"] != "ok" {
		t.Errorf("skipped entry below the limit: files = %v, error = %v", files, err)
	}
}

func TestParseFrontmatterScalars(t *testing.T) {
	cases := []struct{ name, value, want string }{
		{"escaped double quotes", `"asks to \"review since X\"."`, `asks to "review since X".`},
		{"doubled single quotes", `'tickets in ''QA'' status'`, "tickets in 'QA' status"},
		{"YAML-only escape stays as written", `"a\_b"`, `a\_b`},
		{"single quote character", `'`, `'`},
		{"unquoted", "plain: text", "plain: text"},
		{"literal block, keep", "|+\n  one\n  two", "one two"},
		{"folded block with indentation", ">2-\n  one\n  two", "one two"},
		{"text that starts like a block", "> quoted", "> quoted"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseFrontmatter("---\ndescription: " + tc.value + "\nname: n\n---\n"); got.Description != tc.want || got.Name != "n" {
				t.Fatalf("got %+v, want description %q", got, tc.want)
			}
		})
	}
}

func TestResolveSourceRelativePaths(t *testing.T) {
	for raw, want := range map[string]string{".": "", "./": "", "./a/../b/": "b", "/plugins/x": "plugins/x"} {
		got, err := ResolveSource(json.RawMessage(`"`+raw+`"`), "gitlab", "git.example.com", "grp/mp")
		if err != nil || got.RelPath != want {
			t.Errorf("ResolveSource(%q) = %q, %v; want %q", raw, got.RelPath, err, want)
		}
	}

	if _, err := ResolveSource(json.RawMessage(`"../other"`), "gitlab", "git.example.com", "grp/mp"); err == nil {
		t.Error("expected an error for a path outside the repository")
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
