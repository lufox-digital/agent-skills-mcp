package store

import (
	"path"
	"sort"
	"strings"
	"sync/atomic"
	"unicode"
)

type snapshot struct {
	skills []*Skill
	byID   map[string]*Skill
	byName map[string][]*Skill
	stats  SyncStats
}

// Store holds an immutable, atomically swapped index of all skills.
// Readers never block on background syncs.
type Store struct {
	snap atomic.Pointer[snapshot]
}

// New creates an empty Store.
func New() *Store {
	s := &Store{}
	s.snap.Store(&snapshot{
		byID:   make(map[string]*Skill),
		byName: make(map[string][]*Skill),
		stats: SyncStats{
			BySource: make(map[string]int),
		},
	})

	return s
}

// Replace atomically swaps the full skill index with a new snapshot.
func (s *Store) Replace(skills []*Skill, stats SyncStats) {
	sorted := make([]*Skill, len(skills))
	copy(sorted, skills)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Priority != sorted[j].Priority {
			return sorted[i].Priority > sorted[j].Priority
		}

		return sorted[i].ID < sorted[j].ID
	})

	byID := make(map[string]*Skill, len(sorted))
	byName := make(map[string][]*Skill, len(sorted))

	for _, sk := range sorted {
		byID[strings.ToLower(sk.ID)] = sk
		key := strings.ToLower(sk.Name)
		byName[key] = append(byName[key], sk)
	}

	s.snap.Store(&snapshot{
		skills: sorted,
		byID:   byID,
		byName: byName,
		stats:  stats,
	})
}

// Skills returns the indexed skills. Callers must not modify them.
func (s *Store) Skills() []*Skill {
	return s.snap.Load().skills
}

// Stats returns metadata from the latest completed sync.
func (s *Store) Stats() SyncStats {
	return s.snap.Load().stats
}

// List returns all skills optionally filtered by source and/or category.
func (s *Store) List(source, category string) []SkillSummary {
	snap := s.snap.Load()
	source = strings.ToLower(strings.TrimSpace(source))
	category = strings.ToLower(strings.TrimSpace(category))

	out := make([]SkillSummary, 0, len(snap.skills))

	for _, sk := range snap.skills {
		if source != "" && strings.ToLower(sk.Source) != source {
			continue
		}

		if category != "" && strings.ToLower(sk.Category) != category {
			continue
		}

		out = append(out, toSummary(sk, 0))
	}

	return out
}

// Search performs weighted token matching across skill metadata and SKILL.md content.
func (s *Store) Search(query, source string, limit int) []SkillSummary {
	snap := s.snap.Load()
	source = strings.ToLower(strings.TrimSpace(source))

	if limit <= 0 || limit > 50 {
		limit = 15
	}

	tokens := tokenize(query)
	if len(tokens) == 0 {
		all := s.List(source, "")
		if len(all) > limit {
			return all[:limit]
		}

		return all
	}

	type scored struct {
		skill *Skill
		score float64
	}

	var hits []scored
	qLower := strings.ToLower(strings.TrimSpace(query))

	for _, sk := range snap.skills {
		if source != "" && strings.ToLower(sk.Source) != source {
			continue
		}

		score := scoreSkill(sk, qLower, tokens)
		if score > 0 {
			hits = append(hits, scored{skill: sk, score: score})
		}
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}

		if hits[i].skill.Priority != hits[j].skill.Priority {
			return hits[i].skill.Priority > hits[j].skill.Priority
		}

		return hits[i].skill.ID < hits[j].skill.ID
	})

	if len(hits) > limit {
		hits = hits[:limit]
	}

	out := make([]SkillSummary, 0, len(hits))
	for _, h := range hits {
		out = append(out, toSummary(h.skill, h.score))
	}

	return out
}

// Get resolves a skill by exact ID (e.g. "public/typo3-conformance") or by skill name
// (preferring the highest-priority marketplace on name collisions).
func (s *Store) Get(idOrName string) (*Skill, bool) {
	snap := s.snap.Load()
	key := strings.ToLower(strings.TrimSpace(idOrName))
	if key == "" {
		return nil, false
	}

	if sk, ok := snap.byID[key]; ok {
		return sk, true
	}

	if matches := snap.byName[key]; len(matches) > 0 {
		return matches[0], true
	}

	return nil, false
}

// GetFile returns a supporting file (e.g. "references/guide.md") after path traversal validation.
func (s *Store) GetFile(idOrName, relPath string) (string, bool) {
	sk, ok := s.Get(idOrName)
	if !ok {
		return "", false
	}

	clean := CleanRelPath(relPath)
	if clean == "" {
		return "", false
	}

	content, exists := sk.Files[clean]

	return content, exists
}

// CleanRelPath normalizes a relative POSIX path and rejects absolute paths or traversals.
func CleanRelPath(raw string) string {
	raw = strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if raw == "" || strings.HasPrefix(raw, "/") {
		return ""
	}

	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return ""
	}

	return cleaned
}

func toSummary(sk *Skill, score float64) SkillSummary {
	return SkillSummary{
		ID:          sk.ID,
		Name:        sk.Name,
		Description: sk.Description,
		Category:    sk.Category,
		Source:      sk.Source,
		Package:     sk.Package,
		RepoURL:     sk.RepoURL,
		FileCount:   len(sk.FileList),
		Score:       score,
	}
}

func scoreSkill(sk *Skill, qLower string, tokens []string) float64 {
	nameL := strings.ToLower(sk.Name)
	idL := strings.ToLower(sk.ID)
	pkgL := strings.ToLower(sk.Package)
	catL := strings.ToLower(sk.Category)
	descL := strings.ToLower(sk.Description)
	bodyL := strings.ToLower(sk.SkillMD)

	var score float64
	if nameL == qLower || idL == qLower {
		score += 100
	} else if strings.Contains(nameL, qLower) {
		score += 40
	}

	matchedTokens := 0

	for _, tok := range tokens {
		tokScore := scoreToken(tok, nameL, pkgL, catL, descL, bodyL)
		if tokScore > 0 {
			matchedTokens++
			score += tokScore
		}
	}

	if matchedTokens == len(tokens) && len(tokens) > 1 {
		score += 15
	}

	return score
}

func scoreToken(tok, nameL, pkgL, catL, descL, bodyL string) float64 {
	var s float64

	switch {
	case nameL == tok:
		s += 30
	case strings.Contains(nameL, tok):
		s += 18
	}

	if strings.Contains(pkgL, tok) {
		s += 10
	}

	if strings.Contains(catL, tok) {
		s += 8
	}

	if strings.Contains(descL, tok) {
		s += 12
	}

	if strings.Contains(bodyL, tok) {
		s += 4
	}

	return s
}

func tokenize(s string) []string {
	fields := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '-' && r != '_'
	})
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))

	for _, f := range fields {
		if len(f) < 2 {
			continue
		}

		if _, dup := seen[f]; dup {
			continue
		}

		seen[f] = struct{}{}
		out = append(out, f)
	}

	return out
}
