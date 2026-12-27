package auth

import (
	"encoding/json"
	"testing"
)

func TestFlexIntAcceptsNumericStringsAndNumbers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  int
	}{
		{"php string id", `{"license_id":"86"}`, 86},
		{"json number id", `{"license_id":86}`, 86},
		{"absent id", `{}`, 0},
		{"null id", `{"license_id":null}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var v struct {
				LicenseID flexInt `json:"license_id"`
			}
			if err := json.Unmarshal([]byte(tc.input), &v); err != nil {
				t.Fatalf("unmarshal %s: %v", tc.input, err)
			}
			if int(v.LicenseID) != tc.want {
				t.Fatalf("got %d, want %d", int(v.LicenseID), tc.want)
			}
		})
	}
	var v struct {
		LicenseID flexInt `json:"license_id"`
	}
	if err := json.Unmarshal([]byte(`{"license_id":"not-a-number"}`), &v); err == nil {
		t.Fatal("expected error for non-numeric license id")
	}
}
