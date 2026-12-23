package sync

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	gosync "sync"
	"time"
	"unicode/utf8"

	"github.com/lufox-digital/agent-skills-mcp/internal/config"
	"github.com/lufox-digital/agent-skills-mcp/internal/store"
)

// maxExpansion limits how far an archive may expand, relative to the compressed size limit.
// It also covers entries that are skipped, because skipping them still decompresses them.
const maxExpansion = 20

var (
	errArchiveExpanded = errors.New("archive exceeded the decompression limit")
	errPrivateProject  = errors.New("project is private")
)

type httpStatusError struct {
	code int
	host string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("HTTP %d from %s", e.code, e.host)
}

// Syncer downloads marketplace manifests and skill repositories over HTTPS tarballs
// (no external git binary, no shell exec) and updates the atomic skill store.
type Syncer struct {
	cfg    config.Config
	store  *store.Store
	client *http.Client
	logger *slog.Logger

	mu      gosync.Mutex
	running bool
	pending bool
}

// New creates a hardened Syncer with redirect host validation (SSRF protection).
func New(cfg config.Config, st *store.Store, logger *slog.Logger) *Syncer {
	s := &Syncer{
		cfg:    cfg,
		store:  st,
		logger: logger,
	}
	s.client = &http.Client{
		Timeout: cfg.HTTPTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("stopped after 5 redirects")
			}

			if req.URL.Scheme != "https" {
				return fmt.Errorf("refusing non-https redirect to %s", req.URL.Scheme)
			}

			if !s.isHostAllowed(req.URL.Host) {
				return fmt.Errorf("refusing redirect to disallowed host %q", req.URL.Host)
			}

			if len(via) > 0 && !strings.EqualFold(via[0].URL.Host, req.URL.Host) {
				req.Header.Del("Authorization")
				req.Header.Del("PRIVATE-TOKEN")
			}

			return nil
		},
	}

	return s
}

// TriggerAsync schedules a non-blocking background sync. Multiple concurrent webhook
// triggers coalesce into a single follow-up sync run.
func (s *Syncer) TriggerAsync(ctx context.Context, reason string) {
	s.mu.Lock()
	if s.running {
		s.pending = true
		s.mu.Unlock()
		s.logger.Info("sync already running; coalesced follow-up trigger", "reason", reason)

		return
	}

	s.running = true
	s.mu.Unlock()

	go func() {
		for {
			s.logger.Info("starting marketplace sync", "reason", reason)
			s.SyncOnce(ctx)

			s.mu.Lock()
			if s.pending {
				s.pending = false
				reason = "coalesced-webhook"
				s.mu.Unlock()

				continue
			}

			s.running = false
			s.mu.Unlock()

			return
		}
	}()
}

// RunPeriodic executes periodic fallback syncs until ctx is canceled.
func (s *Syncer) RunPeriodic(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.SyncInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.TriggerAsync(ctx, "periodic")
		}
	}
}

// syncResult is the outcome for one marketplace or one of its plugins.
type syncResult struct {
	skills   []*store.Skill
	retained int // skills taken over from the previous snapshot
	withheld int // plugins left out because their project is private
	errs     []string
}

// SyncOnce fetches all configured marketplaces and atomically replaces the store snapshot.
// Skills of a source that fails temporarily stay in the index in their last fetched version.
func (s *Syncer) SyncOnce(ctx context.Context) {
	start := time.Now()
	var (
		total    syncResult
		bySource = make(map[string]int)
	)

	for _, mp := range s.cfg.Marketplaces {
		res := s.syncMarketplace(ctx, mp)
		total.skills = append(total.skills, res.skills...)
		total.retained += res.retained
		total.withheld += res.withheld
		total.errs = append(total.errs, res.errs...)
		bySource[mp.ID] = len(res.skills)
	}

	for _, msg := range total.errs {
		s.logger.Warn("marketplace sync error", "error", msg)
	}

	prevStats := s.store.Stats()
	// An outage must not empty the index, but projects that turned private have to leave it.
	if len(total.skills) == 0 && prevStats.TotalSkills > 0 && total.withheld == 0 {
		prevStats.Errors = total.errs
		s.store.Replace(s.store.Skills(), prevStats)
		s.logger.Error("marketplace sync produced 0 skills; keeping previous snapshot", "errors", len(total.errs))

		return
	}

	lastSyncAt := time.Now().UTC()
	if total.retained > 0 && total.retained == len(total.skills) {
		lastSyncAt = prevStats.LastSyncAt // nothing was fetched
	}

	stats := store.SyncStats{
		LastSyncAt:  lastSyncAt,
		DurationMs:  time.Since(start).Milliseconds(),
		TotalSkills: len(total.skills),
		BySource:    bySource,
		Errors:      total.errs,
	}
	s.store.Replace(total.skills, stats)
	s.logger.Info("marketplace sync completed",
		"total_skills", len(total.skills),
		"retained_skills", total.retained,
		"by_source", bySource,
		"errors", len(total.errs),
		"duration_ms", stats.DurationMs,
	)
}

// failed builds the result for a source that could not be fetched. It keeps the skills
// selected by keep, unless the source is gone.
func (s *Syncer) failed(err error, msg string, keep func(*store.Skill) bool) syncResult {
	res := syncResult{errs: []string{msg}}

	if statusErr, ok := errors.AsType[*httpStatusError](err); ok &&
		(statusErr.code == http.StatusNotFound || statusErr.code == http.StatusGone) {
		return res
	}

	for _, sk := range s.store.Skills() {
		if keep(sk) {
			res.skills = append(res.skills, sk)
		}
	}

	res.retained = len(res.skills)

	return res
}

func (s *Syncer) syncMarketplace(ctx context.Context, mp config.MarketplaceConfig) syncResult {
	fromMarketplace := func(sk *store.Skill) bool { return sk.Source == mp.ID }

	mpFiles, err := s.fetchRepoTarball(ctx, mp.Platform, mp.Host, mp.Repo, mp.Ref, mp.Token)
	if err != nil {
		return s.failed(err, fmt.Sprintf("marketplace %s (%s/%s): %v", mp.ID, mp.Host, mp.Repo, err), fromMarketplace)
	}

	manifestRaw, ok := mpFiles[".claude-plugin/marketplace.json"]
	if !ok {
		manifestRaw, ok = mpFiles[".agents/plugins/marketplace.json"]
	}

	if !ok {
		repoURL := fmt.Sprintf("https://%s/%s", mp.Host, mp.Repo)
		direct := ExtractSkillsFromFiles(mpFiles, mp.ID, mp.Priority, mp.Repo, "general", "", repoURL)
		if len(direct) > 0 {
			return syncResult{skills: direct}
		}

		return syncResult{errs: []string{fmt.Sprintf("marketplace %s: no marketplace.json or SKILL.md found", mp.ID)}}
	}

	var manifest MarketplaceManifest
	if err := json.Unmarshal([]byte(manifestRaw), &manifest); err != nil {
		return s.failed(err, fmt.Sprintf("marketplace %s: invalid marketplace.json: %v", mp.ID, err), fromMarketplace)
	}

	return s.syncManifest(ctx, mp, mpFiles, manifest)
}

func (s *Syncer) syncManifest(
	ctx context.Context,
	mp config.MarketplaceConfig,
	mpFiles map[string]string,
	manifest MarketplaceManifest,
) syncResult {
	var (
		wg      gosync.WaitGroup
		results = make([]syncResult, len(manifest.Plugins))
		sem     = make(chan struct{}, s.cfg.SyncConcurrency)
	)

	for i, entry := range manifest.Plugins {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()

			results[i] = s.syncPlugin(ctx, mp, mpFiles, entry)
		})
	}

	wg.Wait()

	// Merge in manifest order, so that the first plugin wins when two define the same skill.
	var merged syncResult
	seen := make(map[string]struct{})

	for _, res := range results {
		merged.errs = append(merged.errs, res.errs...)
		merged.withheld += res.withheld

		for _, sk := range res.skills {
			if _, dup := seen[sk.ID]; dup {
				continue
			}

			seen[sk.ID] = struct{}{}
			merged.skills = append(merged.skills, sk)

			if res.retained > 0 {
				merged.retained++
			}
		}
	}

	return merged
}

func (s *Syncer) syncPlugin(
	ctx context.Context,
	mp config.MarketplaceConfig,
	mpFiles map[string]string,
	entry PluginEntry,
) syncResult {
	source, err := ResolveSource(entry.RawSource, mp.Platform, mp.Host, mp.Repo)
	if err != nil {
		return syncResult{errs: []string{fmt.Sprintf("%s/%s: %v", mp.ID, entry.Name, err)}}
	}

	files, err := s.loadPluginFiles(ctx, mp, mpFiles, source)
	if errors.Is(err, errPrivateProject) {
		s.logger.Info("skipping private project", "marketplace", mp.ID, "plugin", entry.Name, "repo", source.Repo)

		return syncResult{withheld: 1}
	}

	if err != nil {
		return s.failed(err, fmt.Sprintf("%s/%s (%s): %v", mp.ID, entry.Name, source.Repo, err), func(sk *store.Skill) bool {
			return sk.Source == mp.ID && sk.RepoURL == source.RepoURL
		})
	}

	return syncResult{
		skills: ExtractSkillsFromFiles(files, mp.ID, mp.Priority, entry.Name, entry.Category, entry.Description, source.RepoURL),
	}
}

func (s *Syncer) loadPluginFiles(
	ctx context.Context,
	mp config.MarketplaceConfig,
	mpFiles map[string]string,
	source ResolvedSource,
) (map[string]string, error) {
	if source.Kind == "relative" {
		return filterSubtree(mpFiles, source.RelPath), nil
	}

	token := tokenFor(source.Kind, source.Host, mp)
	if s.cfg.GitLabSkipPrivate && source.Kind == "gitlab" && token != "" {
		if err := s.requireSharedProject(ctx, source.Host, source.Repo, token); err != nil {
			return nil, err
		}
	}

	return s.fetchRepoTarball(ctx, source.Kind, source.Host, source.Repo, source.Ref, token)
}

// requireSharedProject returns errPrivateProject unless GitLab states that every signed-in
// user can read the code of the project. An internal or public project can still limit its
// repository to members, which GitLab reports as access level private. Any other failure counts as a failed download, so that
// an unanswered question never adds a project to the index.
func (s *Syncer) requireSharedProject(ctx context.Context, host, repo, token string) error {
	resp, err := s.get(ctx, "gitlab", host, fmt.Sprintf("https://%s/api/v4/projects/%s", host, url.PathEscape(repo)), token)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	var project struct {
		Visibility       string `json:"visibility"`
		RepositoryAccess string `json:"repository_access_level"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&project); err != nil {
		return fmt.Errorf("read visibility from %s: %w", host, err)
	}

	shared := project.Visibility == "internal" || project.Visibility == "public"

	switch {
	case project.Visibility == "private",
		shared && (project.RepositoryAccess == "private" || project.RepositoryAccess == "disabled"):
		return errPrivateProject
	case shared && project.RepositoryAccess == "enabled":
		return nil
	default:
		return fmt.Errorf("%s reports unknown visibility %q with repository access %q",
			host, project.Visibility, project.RepositoryAccess)
	}
}

// tokenFor returns the token of the marketplace that lists the plugin, if the plugin is on
// the same host. A marketplace never uses the token of another one, so that a public catalog
// cannot pull private repositories into the index.
func tokenFor(platform, host string, owner config.MarketplaceConfig) string {
	if owner.Platform == platform && strings.EqualFold(owner.Host, host) {
		return owner.Token
	}

	return ""
}

func (s *Syncer) isHostAllowed(host string) bool {
	_, ok := s.cfg.AllowedHosts[strings.ToLower(host)]

	return ok
}

func (s *Syncer) fetchRepoTarball(ctx context.Context, platform, host, repo, ref, token string) (map[string]string, error) {
	downloadURL, err := buildArchiveURL(platform, host, repo, ref, token != "")
	if err != nil {
		return nil, err
	}

	resp, err := s.get(ctx, platform, host, downloadURL, token)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	return UnpackTarGz(resp.Body, s.cfg.MaxArchiveBytes, s.cfg.MaxFileBytes)
}

// get requests an address of an allowed host. The caller closes the body of the response,
// which always has status 200.
func (s *Syncer) get(ctx context.Context, platform, host, address, token string) (*http.Response, error) {
	if !s.isHostAllowed(host) {
		return nil, fmt.Errorf("disallowed git host %q", host)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, http.NoBody)
	if err != nil {
		return nil, err
	}

	req.Header.Set("User-Agent", "agent-skills-mcp/1.0")
	if token != "" {
		if platform == "github" {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Accept", "application/vnd.github+json")
		} else {
			req.Header.Set("PRIVATE-TOKEN", token)
		}
	}

	resp, err := s.client.Do(req) //nolint:gosec // Host is verified against AllowedHosts allowlist above
	if err != nil {
		// url.Error carries the full URL. After a redirect of a private GitHub
		// archive that URL holds a temporary access token.
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}

		return nil, fmt.Errorf("download from %s: %w", host, err)
	}

	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()

		return nil, &httpStatusError{code: resp.StatusCode, host: host}
	}

	return resp, nil
}

// buildArchiveURL returns the archive address of a repository. GitHub limits anonymous API
// calls to 60 per hour, less than one sync of a larger marketplace can need. Anonymous
// downloads therefore use the archive links of github.com, which are not part of the API.
func buildArchiveURL(platform, host, repo, ref string, authenticated bool) (string, error) {
	switch platform {
	case "github":
		if !authenticated {
			if ref == "" {
				ref = "HEAD"
			}

			return fmt.Sprintf("https://github.com/%s/archive/%s.tar.gz", repo, url.PathEscape(ref)), nil
		}

		if ref != "" {
			return fmt.Sprintf("https://api.github.com/repos/%s/tarball/%s", repo, url.PathEscape(ref)), nil
		}

		return fmt.Sprintf("https://api.github.com/repos/%s/tarball", repo), nil
	case "gitlab":
		encodedProject := url.PathEscape(repo)
		u := fmt.Sprintf("https://%s/api/v4/projects/%s/repository/archive.tar.gz", host, encodedProject)
		if ref != "" {
			u += "?sha=" + url.QueryEscape(ref)
		}

		return u, nil
	default:
		return "", fmt.Errorf("unsupported platform %q", platform)
	}
}

// cappedReader fails once more than left bytes were read.
type cappedReader struct {
	r    io.Reader
	left int64
}

func (c *cappedReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.left -= int64(n)

	if c.left < 0 {
		return n, errArchiveExpanded
	}

	return n, err
}

// UnpackTarGz safely extracts UTF-8 regular files from a gzipped tarball with size caps
// and path traversal checks.
func UnpackTarGz(r io.Reader, maxArchiveBytes, maxFileBytes int64) (map[string]string, error) {
	limited := io.LimitReader(r, maxArchiveBytes+1)
	gz, err := gzip.NewReader(limited)
	if err != nil {
		return nil, fmt.Errorf("gzip reader: %w", err)
	}
	defer func() { _ = gz.Close() }()

	maxUncompressed := maxArchiveBytes * 2
	var totalRead int64

	tr := tar.NewReader(&cappedReader{r: gz, left: maxArchiveBytes * maxExpansion})
	files := make(map[string]string)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, fmt.Errorf("tar read: %w", err)
		}

		if hdr.Typeflag != tar.TypeReg || hdr.Size <= 0 || hdr.Size > maxFileBytes {
			continue
		}

		rel := store.CleanRelPath(stripTopDir(hdr.Name))
		if rel == "" || shouldSkipPath(rel) {
			continue
		}

		totalRead += hdr.Size
		if totalRead > maxUncompressed {
			return nil, fmt.Errorf("archive exceeded uncompressed safety limit (%d bytes)", maxUncompressed)
		}

		data, err := io.ReadAll(io.LimitReader(tr, maxFileBytes+1))
		if err != nil {
			return nil, err
		}

		if int64(len(data)) > maxFileBytes || !utf8.Valid(data) {
			continue
		}

		files[rel] = string(data)
	}

	return files, nil
}

// ExtractSkillsFromFiles discovers every SKILL.md inside a repository (supporting both
// single-skill repos and multi-skill packages).
func ExtractSkillsFromFiles(
	files map[string]string,
	sourceID string,
	priority int,
	pkgName string,
	category string,
	fallbackDesc string,
	repoURL string,
) []*store.Skill {
	var skillDirs []string
	for p := range files {
		if path.Base(p) == "SKILL.md" {
			skillDirs = append(skillDirs, path.Dir(p))
		}
	}

	sort.Strings(skillDirs)

	out := make([]*store.Skill, 0, len(skillDirs))
	seenID := make(map[string]struct{}, len(skillDirs))

	for _, dir := range skillDirs {
		sk := buildSkill(files, dir, sourceID, priority, pkgName, category, fallbackDesc, repoURL)
		if _, exists := seenID[sk.ID]; exists {
			continue
		}

		seenID[sk.ID] = struct{}{}
		out = append(out, sk)
	}

	return out
}

func buildSkill(
	files map[string]string,
	dir, sourceID string,
	priority int,
	pkgName, category, fallbackDesc, repoURL string,
) *store.Skill {
	skillMDPath := "SKILL.md"
	if dir != "." {
		skillMDPath = dir + "/SKILL.md"
	}

	skillMD := files[skillMDPath]
	fm := ParseFrontmatter(skillMD)

	name := fm.Name
	if name == "" {
		if dir != "." {
			name = path.Base(dir)
		} else {
			name = pkgName
		}
	}

	desc := fm.Description
	if desc == "" {
		desc = fallbackDesc
	}

	cat := category
	if cat == "" {
		cat = "general"
	}

	supporting := make(map[string]string)
	var fileList []string

	prefix := ""
	if dir != "." {
		prefix = dir + "/"
	}

	for p, content := range files {
		if p == skillMDPath {
			continue
		}

		if prefix != "" && !strings.HasPrefix(p, prefix) {
			continue
		}

		rel := strings.TrimPrefix(p, prefix)
		if dir == "." && strings.Contains(rel, "/SKILL.md") {
			continue
		}

		supporting[rel] = content
		fileList = append(fileList, rel)
	}

	sort.Strings(fileList)

	return &store.Skill{
		ID:          fmt.Sprintf("%s/%s", sourceID, strings.ToLower(strings.TrimSpace(name))),
		Name:        name,
		Description: desc,
		Category:    cat,
		Source:      sourceID,
		Priority:    priority,
		Package:     pkgName,
		RepoURL:     repoURL,
		SkillMD:     skillMD,
		Files:       supporting,
		FileList:    fileList,
	}
}

func filterSubtree(files map[string]string, prefix string) map[string]string {
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		return files
	}

	p := prefix + "/"
	sub := make(map[string]string)

	for k, v := range files {
		if strings.HasPrefix(k, p) {
			sub[strings.TrimPrefix(k, p)] = v
		}
	}

	return sub
}

func stripTopDir(p string) string {
	p = strings.TrimPrefix(p, "./")
	idx := strings.IndexByte(p, '/')
	if idx < 0 || idx+1 >= len(p) {
		return ""
	}

	return p[idx+1:]
}

func shouldSkipPath(rel string) bool {
	for _, p := range strings.Split(rel, "/") {
		switch p {
		case ".git", "node_modules", "vendor", ".venv", "__pycache__":
			return true
		}
	}

	return false
}
