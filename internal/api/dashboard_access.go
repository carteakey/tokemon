package api

import "os"

const dashboardTokenKey = "TOKEMON_DASHBOARD_TOKEN"

// ResolveDashboardToken decides dashboard token access at server startup. The
// first source that sets the token wins, in the order flag (nil when not
// passed), environment, config file. An empty value there closes token access;
// only when no source sets it is the ingest token inherited.
func ResolveDashboardToken(flagValue *string, fileValues map[string]string, ingestToken string) (token string, inherited bool) {
	if flagValue != nil {
		return *flagValue, false
	}
	if value, ok := os.LookupEnv(dashboardTokenKey); ok {
		return value, false
	}
	if value, ok := fileValues[dashboardTokenKey]; ok {
		return value, false
	}
	return ingestToken, ingestToken != ""
}
