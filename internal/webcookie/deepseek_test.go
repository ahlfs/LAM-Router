package webcookie

import "testing"

func TestNormalizeDeepSeekToken(t *testing.T) {
	cases := map[string]string{
		// Signed in: the wrapper carries a real string value.
		`{"value":"abc123def456ghi789","__version":"0"}`: "abc123def456ghi789",
		// Guest: the client still writes the key, with a null value. Reading this
		// as a credential is the false positive this test locks out.
		`{"value":null,"__version":"0"}`: "",
		`{"value":123}`:                  "",
		`"raw-quoted-token"`:             "raw-quoted-token",
		`raw-token`:                      "raw-token",
		``:                               "",
		`   `:                            "",
	}
	for in, want := range cases {
		if got := NormalizeDeepSeekToken(in); got != want {
			t.Errorf("NormalizeDeepSeekToken(%q) = %q, want %q", in, got, want)
		}
	}
}
