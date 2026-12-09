package quiz

import (
	"strings"
	"testing"
)

func TestParseCSV(t *testing.T) {
	qs, errs := ParseCSV(strings.NewReader("\ufeffType,Question,Options,Answer,Points\r\n" +
		"text,\"Who, exactly?\",,Me,\r\n" +
		"mcq,Pick,a|b|c,b,20\r\n" +
		"mcq,Pick2,a|b|c,C,\r\n" +
		"mcq,Pick3,a|b|c,a,\r\n\r\n"))
	if len(errs) > 0 || len(qs) != 4 {
		t.Fatalf("errs=%v n=%d", errs, len(qs))
	}
	if qs[0].Body != "Who, exactly?" || qs[0].Points != 10 || qs[0].Answer != "Me" {
		t.Fatalf("text row wrong: %+v", qs[0])
	}
	if *qs[1].CorrectIndex != 1 || qs[1].Points != 20 || *qs[2].CorrectIndex != 2 || *qs[3].CorrectIndex != 0 {
		t.Fatal("mcq answer resolution wrong")
	}
}

func TestParseCSVErrors(t *testing.T) {
	_, errs := ParseCSV(strings.NewReader("type,question,options,answer\nmcq,Q,a,a\nmcq,Q,a|b,z\nfoo,Q,,\ntext,,,\n"))
	if len(errs) != 4 {
		t.Fatalf("want 4 row errors, got %v", errs)
	}
	if _, errs := ParseCSV(strings.NewReader("question\nhi\n")); len(errs) != 1 {
		t.Fatal("missing type column must be rejected")
	}
}

func TestNormNameFolds(t *testing.T) {
	for _, s := range []string{"Team A", "team a", "TEAM-A", " team  a. "} {
		if NormName(s) != NormName("Team A") {
			t.Fatalf("%q should equal Team A", s)
		}
	}
	if NormName("Team 1") != NormName("Team I") || NormName("Team B") == NormName("Team A") {
		t.Fatal("lookalike folding wrong")
	}
}
