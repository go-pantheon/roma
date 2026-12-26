package main

import (
	"strings"
	"testing"
)

func TestCommandContract(t *testing.T) {
	t.Parallel()
	const draw = `{"match_id":7,"generation":1,"rule":"zero-sum-v1","version":2,"epoch":1,"boot_id":"a","activation_id":"b","player_a":1,"player_b":2,"winner":0,"points":10}`
	const purchase = `{"uid":7,"store":"AppleAppStore","transaction":"x","product":1,"receipt":"abc"}`
	for _, tc := range []struct {
		op, input string
		valid     bool
	}{
		{"settle", draw, true},
		{"settle", strings.Replace(draw, `"winner":0,`, "", 1), false},
		{"settle", strings.Replace(draw, `"winner":0`, `"winner":0,"winner":1`, 1), false},
		{"settle", draw + "{}", false},
		{"match", draw, false},
		{"match", `{"match_id":7}`, true},
		{"purchase", purchase, true},
		{"purchase", strings.Replace(purchase, `"transaction":"x"`, `"transaction":""`, 1), false},
		{"entitlement", purchase, false},
		{"entitlement", `{"uid":7,"store":"AppleAppStore","transaction":"x"}`, true},
		{"purchase", strings.Repeat("x", maxBytes+1), false},
		{"unknown", draw, false},
	} {
		_, err := decode(tc.op, strings.NewReader(tc.input))
		if (err == nil) != tc.valid {
			t.Errorf("%s valid=%t got %v", tc.op, tc.valid, err)
		}
	}
}

func TestRegistrationRequired(t *testing.T) {
	t.Parallel()
	_, err := decode("settle", strings.NewReader(`{"match_id":7,"player_a":1,"player_b":2,"winner":1,"points":10}`))
	if err == nil {
		t.Fatal("unbound result accepted without registered generation and owner")
	}
}
