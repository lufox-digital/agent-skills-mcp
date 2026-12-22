package store

import "time"

// Skill represents a single indexed Agent Skill (one SKILL.md plus optional supporting files).
type Skill struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Category    string            `json:"category"`
	Source      string            `json:"source"`
	Priority    int               `json:"-"`
	Package     string            `json:"package"`
	RepoURL     string            `json:"repo_url"`
	SkillMD     string            `json:"-"`
	Files       map[string]string `json:"-"`
	FileList    []string          `json:"files"`
}

// SkillSummary is the compact representation returned by search_skills and list_skills.
type SkillSummary struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Category    string   `json:"category"`
	Source      string   `json:"source"`
	Package     string   `json:"package"`
	RepoURL     string   `json:"repo_url,omitempty"`
	FileCount   int      `json:"file_count"`
	Score       float64  `json:"score,omitempty"`
	Files       []string `json:"files,omitempty"`
}

// SyncStats summarizes the last completed marketplace sync.
type SyncStats struct {
	LastSyncAt  time.Time      `json:"last_sync_at"`
	DurationMs  int64          `json:"duration_ms"`
	TotalSkills int            `json:"total_skills"`
	BySource    map[string]int `json:"by_source"`
	Errors      []string       `json:"errors,omitempty"`
}
