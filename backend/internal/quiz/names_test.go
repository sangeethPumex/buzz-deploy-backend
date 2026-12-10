package quiz

import (
	"strings"
	"testing"
)

// variants builds every case x separator x padding x lookalike spelling of a name.
func variants(words []string) []string {
	var out []string
	for _, sep := range []string{"", " ", "   ", "-", "_", ".", " - ", "'", "!", "\t", " ", "​"} {
		base := strings.Join(words, sep)
		for _, s := range []string{base, strings.ToUpper(base), strings.ToLower(base), strings.Title(base)} {
			for _, v := range []string{s, "  " + s + "  ", s + "!", "(" + s + ")", "⭐" + s} {
				out = append(out, v,
					strings.NewReplacer("o", "0", "O", "0").Replace(v),
					strings.NewReplacer("i", "1", "I", "l", "l", "1", "L", "1").Replace(v),
					strings.NewReplacer("s", "5", "S", "5").Replace(v))
			}
		}
	}
	return out
}

func TestNormNameAllSpellingsCollide(t *testing.T) {
	for _, words := range [][]string{{"team", "alpha"}, {"silly", "owls"}, {"quiz", "kings", "10"}, {"los", "bolillos"}} {
		want := NormName(strings.Join(words, " "))
		all := variants(words)
		for _, v := range all {
			if got := NormName(v); got != want {
				t.Fatalf("%q -> %q, want %q", v, got, want)
			}
		}
		t.Logf("%v: %d spellings collide", words, len(all))
	}
}

func TestNormNameDifferentNamesStayDifferent(t *testing.T) {
	names := []string{
		"Team A", "Team B", "Team AA", "A Team", "Team", "Teams", "Team 2", "Team 3", "Team 10", "Team 100",
		"Alpha", "Alpah", "Alphas", "Team Alpha", "Alpha Team", "Quiz Kings", "Quiz Queens",
		"Équipe", "Equipe", "Команда", "チーム", "队伍",
		// vowel signs are the only difference between these
		"कल", "काला", "कील", "கல", "காலை", "கிளி", "ক", "কা",
	}
	seen := map[string]string{}
	for _, n := range names {
		k := NormName(n)
		if k == "" {
			t.Errorf("%q normalises to nothing", n)
		}
		if other, ok := seen[k]; ok {
			t.Errorf("%q and %q are wrongly treated as the same name (%q)", n, other, k)
		}
		seen[k] = n
	}
}

func TestNormNameNothingUsable(t *testing.T) {
	for _, s := range []string{"", "   ", "...", "-_-", "🔥🔥", "​​", "́"} {
		if k := NormName(s); k != "" {
			t.Errorf("%q -> %q, want empty", s, k)
		}
	}
}
