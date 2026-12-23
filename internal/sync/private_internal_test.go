package sync

import (
	"net/http"
	"slices"
	"testing"
)

func TestSyncOnceSkipsPrivateGitLabProjects(t *testing.T) {
	t.Parallel()

	const api = "https://git.example.com/api/v4/projects/team%2F"

	archive := func(name string) string { return api + name + "/repository/archive.tar.gz" }

	forge := &fakeForge{
		archives: map[string][]byte{
			gitlabArchiveURL: tarGz(t, tarEntry{name: "r/.claude-plugin/marketplace.json", content: `{"plugins":[
				{"name":"open","source":{"source":"url","url":"https://git.example.com/team/open.git"}},
				{"name":"secret","source":{"source":"url","url":"git@git.example.com:team/secret.git"}},
				{"name":"unclear","source":{"source":"url","url":"https://git.example.com/team/unclear.git"}},
				{"name":"broken","source":{"source":"url","url":"https://git.example.com/team/broken.git"}}
			]}`}),
			archive("open"):    tarGz(t, tarEntry{name: "r/SKILL.md", content: skillMD("open")}),
			archive("secret"):  tarGz(t, tarEntry{name: "r/SKILL.md", content: skillMD("secret")}),
			archive("unclear"): tarGz(t, tarEntry{name: "r/SKILL.md", content: skillMD("unclear")}),
			archive("broken"):  tarGz(t, tarEntry{name: "r/SKILL.md", content: skillMD("broken")}),
			api + "open":       []byte(`{"visibility":"internal"}`),
			api + "secret":     []byte(`{"visibility":"private"}`),
			api + "unclear":    []byte(`{}`),
			api + "broken":     []byte(`{"visibility":"internal"}`),
		},
		statuses: map[string]int{api + "broken": http.StatusBadGateway},
	}

	names := func(skip bool) ([]string, int) {
		s, st := newTestSyncer(forge, gitlabMarketplace())
		s.cfg.GitLabSkipPrivate = skip
		s.SyncOnce(t.Context())

		var got []string
		for _, sk := range st.Skills() {
			got = append(got, sk.Name)
		}

		slices.Sort(got)

		return got, len(st.Stats().Errors)
	}

	got, errs := names(true)
	if want := []string{"open"}; !slices.Equal(got, want) {
		t.Errorf("skills with skipping = %v, want %v", got, want)
	}

	if errs != 2 { // unclear and broken; a private project is no error
		t.Errorf("errors with skipping = %d, want 2", errs)
	}

	if token := forge.request(t, api+"secret").Header.Get("PRIVATE-TOKEN"); token != "lab-test" {
		t.Errorf("visibility request used token %q", token)
	}

	got, errs = names(false)
	if want := []string{"broken", "open", "secret", "unclear"}; !slices.Equal(got, want) || errs != 0 {
		t.Errorf("without skipping: skills = %v, errors = %d, want %v and 0", got, errs, want)
	}
}
