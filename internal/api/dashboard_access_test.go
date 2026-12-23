package api

import (
	"os"
	"testing"
)

func TestResolveDashboardToken(t *testing.T) {
	ptr := func(value string) *string { return &value }
	for _, tc := range []struct {
		name            string
		flag, env, file *string
		ingest, want    string
		inherited       bool
	}{
		{name: "absent inherits", ingest: "ing", want: "ing", inherited: true},
		{name: "nothing configured"},
		{name: "flag beats env and file", flag: ptr("f"), env: ptr("e"), file: ptr("c"), ingest: "ing", want: "f"},
		{name: "empty flag beats env", flag: ptr(""), env: ptr("e"), ingest: "ing"},
		{name: "empty env beats file", env: ptr(""), file: ptr("c"), ingest: "ing"},
		{name: "empty file closes", file: ptr(""), ingest: "ing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(dashboardTokenKey, "")
			if tc.env == nil {
				if err := os.Unsetenv(dashboardTokenKey); err != nil {
					t.Fatal(err)
				}
			} else {
				t.Setenv(dashboardTokenKey, *tc.env)
			}
			values := map[string]string{}
			if tc.file != nil {
				values[dashboardTokenKey] = *tc.file
			}
			got, inherited := ResolveDashboardToken(tc.flag, values, tc.ingest)
			if got != tc.want || inherited != tc.inherited {
				t.Fatalf("got (%q, %v), want (%q, %v)", got, inherited, tc.want, tc.inherited)
			}
		})
	}
}
