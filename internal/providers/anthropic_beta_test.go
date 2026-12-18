package providers

import "testing"

func TestMergeAnthropicBeta(t *testing.T) {
	cases := []struct {
		name     string
		existing string
		extra    string
		want     string
	}{
		{"empty existing", "", "oauth-2025-04-20", "oauth-2025-04-20"},
		{"appends", "a,b", "c", "a,b,c"},
		{"drops duplicate", "a,b", "b,c", "a,b,c"},
		{"trims blanks", " a , ,b ", " b ", "a,b"},
		{"both empty", "", "", ""},
	}

	for _, tc := range cases {
		if got := MergeAnthropicBeta(tc.existing, tc.extra); got != tc.want {
			t.Errorf("%s: MergeAnthropicBeta(%q, %q) = %q, want %q", tc.name, tc.existing, tc.extra, got, tc.want)
		}
	}
}
