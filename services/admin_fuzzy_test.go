package services

import "testing"

func TestAdminFuzzyMatching_TyposAliasesMultiTokenAndNumericGuards(t *testing.T) {
	// 1. Empty query matches everything
	if !MatchesAdminQuery("", "Haldwani → Bageshwar") {
		t.Errorf("empty query must match all records")
	}

	// 2. Exact substring & typo tolerance across routes, locations, drivers, vehicles
	positiveCases := []struct {
		name   string
		query  string
		fields []string
	}{
		{"exact route substring", "Haldwani", []string{"Suresh", "Haldwani → Bageshwar"}},
		{"route typo bageswar", "bageswar", []string{"Suresh", "Haldwani → Bageshwar"}},
		{"transposition almroa", "almroa", []string{"Ramesh", "Almora → Haldwani"}},
		{"deletion naintal", "naintal", []string{"Nainital → Delhi"}},
		{"insertion haldavani", "haldavani", []string{"Haldwani", "Innova"}},
		{"alias rima -> Reema", "rima", []string{"Reema → Bageshwar"}},
		{"alias kotdwara -> Kotdwar", "kotdwara", []string{"Kotdwar → Pauri"}},
		{"multi-token fuzzy driver + route", "sures bageswar", []string{"Suresh Joshi", "Haldwani → Bageshwar"}},
		{"driver name typo", "rmesh", []string{"Ramesh Singh", "UK04AB1234"}},
		{"vehicle model typo", "inova", []string{"Innova Crysta", "SUV"}},
		{"alphanumeric BID without hyphen", "go0047", []string{"Go-0047", "Priya", "Haldwani → Almora"}},
		{"parcel route fuzzy", "katgodam", []string{"RA-P-1a2b", "Kathgodam", "Nainital"}},
	}

	for _, tc := range positiveCases {
		t.Run(tc.name, func(t *testing.T) {
			if !MatchesAdminQuery(tc.query, tc.fields...) {
				t.Errorf("MatchesAdminQuery(%q, %v) = false, want true", tc.query, tc.fields)
			}
		})
	}

	// 3. Multi-token AND semantics + numeric/ID/phone/plate guards (must NOT false-positive)
	negativeCases := []struct {
		name   string
		query  string
		fields []string
	}{
		{"numeric BID typo Go-0047 vs Go-0048", "Go-0047", []string{"Go-0048", "Suresh", "Bageshwar"}},
		{"phone 1-digit mismatch", "9876543210", []string{"Ramesh", "9876543211"}},
		{"vehicle plate digit mismatch", "UK04AB1234", []string{"Innova", "UK04AB1235"}},
		{"multi-token missing second token", "suresh almora", []string{"Suresh", "Haldwani → Bageshwar"}},
		{"unrelated location", "dehradun", []string{"Bageshwar → Haldwani"}},
		{"hyphenated BID partial split must not match across fields", "go-0047", []string{"Gopeshwar", "0047"}},
	}

	for _, tc := range negativeCases {
		t.Run(tc.name, func(t *testing.T) {
			if MatchesAdminQuery(tc.query, tc.fields...) {
				t.Errorf("MatchesAdminQuery(%q, %v) = true, want false", tc.query, tc.fields)
			}
		})
	}

	// 4. Exact match scores higher than fuzzy typo match
	okExact, scoreExact := ScoreAdminQuery("Bageshwar", "Bageshwar → Haldwani")
	okFuzzy, scoreFuzzy := ScoreAdminQuery("bageswar", "Bageshwar → Haldwani")
	if !okExact || !okFuzzy || scoreExact <= scoreFuzzy {
		t.Errorf("expected exact match score (%v) > fuzzy match score (%v)", scoreExact, scoreFuzzy)
	}
}
