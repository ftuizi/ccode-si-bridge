package main

import "testing"

func TestTokensOf(t *testing.T) {
	cases := []struct {
		body string
		want int
	}{
		{`{"usage":{"prompt_tokens":831,"total_tokens":837}}`, 837},
		{`data: {"usage":{"total_tokens":2918,"estimated":true}}`, 2918},
		{"no usage here", 0},
	}
	for _, c := range cases {
		if got := tokensOf([]byte(c.body)); got != c.want {
			t.Errorf("tokensOf(%q) = %d, want %d", c.body, got, c.want)
		}
	}
}
