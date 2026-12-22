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

// SyncOnce fetches all configured marketplaces and atomically replaces the store snapshot.
func (s *Syncer) SyncOnce(ctx context.Context) {
	start := time.Now()
	var (
		allSkills []*store.Skill
		errs      []string
		bySource  = make(map[string]int)
	)

	for _, mp := range s.cfg.Marketplaces {
		skills, mpErrs := s.syncMarketplace(ctx, mp)
		allSkills = append(allSkills, skills...)
		bySource[mp.ID] = len(skills)
		errs = append(errs, mpErrs...)
	}

	prevStats := s.store.Stats()
	if len(allSkills) > 0 || prevStats.TotalSkills == 0 {
		stats := store.SyncStats{
			LastSyncAt:  time.Now().UTC(),
			DurationMs:  time.Since(start).Milliseconds(),
			TotalSkills: len(allSkills),
			BySource:    bySource,
			Errors:      errs,
		}
		s.store.Replace(allSkills, stats)
		s.logger.Info("marketplace sync completed",
			"total_skills", len(allSkills),
			"by_source", bySource,
			"errors", len(errs),
			"duration_ms", stats.DurationMs,
		)
	} else {
		s.logger.Error("marketplace sync produced 0 skills; keeping previous snapshot", "errors", errs)
	}
}

type syncJob struct {
	entry  PluginEntry
	source ResolvedSource
}

func (s *Syncer) syncMarketplace(ctx context.Context, mp config.MarketplaceConfig) ([]*store.Skill, []string) {
	mpFiles, err := s.fetchRepoTarball(ctx, mp.Platform, mp.Host, mp.Repo, mp.Ref, mp.Token)
	if err != nil {
		msg := fmt.Sprintf("marketplace %s (%s/%s): %v", mp.ID, mp.Host, mp.Repo, err)
		s.logger.Error("failed to fetch marketplace repo", "error", msg)

		return nil, []string{msg}
	}

	manifestRaw, ok := mpFiles[".claude-plugin/marketplace.json"]
	if !ok {
		manifestRaw, ok = mpFiles[".agents/plugins/marketplace.json"]
	}

	if !ok {
		repoURL := fmt.Sprintf("https://%s/%s", mp.Host, mp.Repo)
		direct := ExtractSkillsFromFiles(mpFiles, mp.ID, mp.Priority, mp.Repo, "general", "", repoURL)
		if len(direct) > 0 {
			return direct, nil
		}

		return nil, []string{fmt.Sprintf("marketplace %s: no marketplace.json or SKILL.md found", mp.ID)}
	}

	var manifest MarketplaceManifest
	if err := json.Unmarshal([]byte(manifestRaw), &manifest); err != nil {
		return nil, []string{fmt.Sprintf("marketplace %s: invalid marketplace.json: %v", mp.ID, err)}
	}

	return s.syncManifestJobs(ctx, mp, mpFiles, manifest)
}

func (s *Syncer) syncManifestJobs(
	ctx context.Context,
	mp config.MarketplaceConfig,
	mpFiles map[string]string,
	manifest MarketplaceManifest,
) ([]*store.Skill, []string) {
	var (
		errs []string
		jobs []syncJob
	)

	for _, entry := range manifest.Plugins {
		resolved, err := ResolveSource(entry.RawSource, mp.Platform, mp.Host, mp.Repo)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s/%s: %v", mp.ID, entry.Name, err))

			continue
		}

		jobs = append(jobs, syncJob{entry: entry, source: resolved})
	}

	var (
		wg        gosync.WaitGroup
		mu        gosync.Mutex
		collected []*store.Skill
		sem       = make(chan struct{}, s.cfg.SyncConcurrency)
	)

	for _, j := range jobs {
		wg.Add(1)

		go func(j syncJob) {
			defer wg.Done()

			sem <- struct{}{}
			defer func() { <-sem }()

			repoFiles, err := s.loadJobFiles(ctx, mp, mpFiles, j)
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Sprintf("%s/%s (%s): %v", mp.ID, j.entry.Name, j.source.Repo, err))
				mu.Unlock()

				return
			}

			skills := ExtractSkillsFromFiles(
				repoFiles,
				mp.ID,
				mp.Priority,
				j.entry.Name,
				j.entry.Category,
				j.entry.Description,
				j.source.RepoURL,
			)

			mu.Lock()
			collected = append(collected, skills...)
			mu.Unlock()
		}(j)
	}

	wg.Wait()

	return collected, errs
}

func (s *Syncer) loadJobFiles(
	ctx context.Context,
	mp config.MarketplaceConfig,
	mpFiles map[string]string,
	j syncJob,
) (map[string]string, error) {
	if j.source.Kind == "relative" {
		return filterSubtree(mpFiles, j.source.RelPath), nil
	}

	token := s.tokenFor(j.source.Kind, j.source.Host, mp)

	return s.fetchRepoTarball(ctx, j.source.Kind, j.source.Host, j.source.Repo, j.source.Ref, token)
}

func (s *Syncer) tokenFor(platform, host string, fallback config.MarketplaceConfig) string {
	for _, mp := range s.cfg.Marketplaces {
		if mp.Platform == platform && strings.EqualFold(mp.Host, host) && mp.Token != "" {
			return mp.Token
		}
	}

	if strings.EqualFold(fallback.Host, host) {
		return fallback.Token
	}

	return ""
}

func (s *Syncer) isHostAllowed(host string) bool {
	_, ok := s.cfg.AllowedHosts[strings.ToLower(host)]

	return ok
}

func (s *Syncer) fetchRepoTarball(ctx context.Context, platform, host, repo, ref, token string) (map[string]string, error) {
	if !s.isHostAllowed(host) {
		return nil, fmt.Errorf("disallowed git host %q", host)
	}

	downloadURL, err := buildArchiveURL(platform, host, repo, ref)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, http.NoBody)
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
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, host)
	}

	return UnpackTarGz(resp.Body, s.cfg.MaxArchiveBytes, s.cfg.MaxFileBytes)
}

func buildArchiveURL(platform, host, repo, ref string) (string, error) {
	switch platform {
	case "github":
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

	tr := tar.NewReader(gz)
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
