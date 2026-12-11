package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/tokemon/tokemon/internal/database"
	"github.com/tokemon/tokemon/internal/version"
)

// Machine token management lives behind dashboardAuth (wired in server.go):
// only a dashboard credential can list, create, or revoke tokens. The JSON
// mutations additionally pass requireAPIMutationOrigin, the same
// same-origin bar as the other dashboard JSON APIs — bearer/basic clients
// authenticate explicitly, cookie-backed browser calls must be same-origin.

type createMachineTokenRequest struct {
	Label     string `json:"label"`
	MachineID string `json:"machine_id"`
}

type machineTokenCreateResponse struct {
	Token          database.MachineToken `json:"token"`
	PlaintextToken string                `json:"plaintext_token"`
	HubURL         string                `json:"hub_url"`
	InstallSnippet string                `json:"install_snippet"`
	ComposeSnippet string                `json:"compose_snippet"`
}

func (s *Server) listMachineTokensAPI(w http.ResponseWriter, r *http.Request) {
	tokens, err := s.store.ListMachineTokens(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not list machine tokens"})
		return
	}
	if tokens == nil {
		tokens = []database.MachineToken{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": tokens})
}

func (s *Server) createMachineTokenAPI(w http.ResponseWriter, r *http.Request) {
	if !s.requireAPIMutationOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin mutation rejected"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
	var request createMachineTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid machine token JSON"})
		return
	}
	token, plaintext, err := s.store.CreateMachineToken(r.Context(), request.Label, request.MachineID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	hubURL := s.hubURLForRequest(r)
	writeJSON(w, http.StatusCreated, machineTokenCreateResponse{
		Token:          token,
		PlaintextToken: plaintext,
		HubURL:         hubURL,
		InstallSnippet: machineTokenInstallSnippet(hubURL, plaintext, token.MachineID),
		ComposeSnippet: machineTokenComposeSnippet(hubURL, plaintext, token.MachineID),
	})
}

func (s *Server) revokeMachineTokenAPI(w http.ResponseWriter, r *http.Request) {
	if !s.requireAPIMutationOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin mutation rejected"})
		return
	}
	token, err := s.store.RevokeMachineToken(r.Context(), strings.TrimSpace(r.PathValue("id")))
	if errors.Is(err, database.ErrMachineTokenNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "machine token not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not revoke machine token"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token})
}

// hubURLForRequest derives the agent-facing hub base URL from the request
// the operator just made: TLS (or a trusted proxy asserting HTTPS) decides
// the scheme, the Host header decides the authority.
func (s *Server) hubURLForRequest(r *http.Request) string {
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return ""
	}
	scheme := "http"
	if r.TLS != nil || s.trustedProxyHTTPS(r) {
		scheme = "https"
	}
	return scheme + "://" + host
}

var machineTokenReleaseVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?$`)

// machineTokenReleaseArg returns the --version argument for the install
// snippet when this build is a release build; development builds omit it
// and the installer falls back to a tokemon binary already on PATH.
func machineTokenReleaseArg() string {
	release := strings.TrimPrefix(strings.TrimSpace(version.Version), "v")
	if !machineTokenReleaseVersion.MatchString(release) {
		return ""
	}
	return " --version " + release
}

// shellQuote renders a value as a single-quoted POSIX shell word.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// machineTokenInstallSnippet is the one-line macOS/Linux enrollment command.
// The token travels over stdin (--token-stdin), never as an installer
// argument, matching deploy/install-agent.sh's rejection of inline tokens.
func machineTokenInstallSnippet(hubURL, plaintext, machineID string) string {
	var builder strings.Builder
	builder.WriteString("printf '%s\\n' " + shellQuote(plaintext) + " | bash deploy/install-agent.sh --server " + shellQuote(hubURL))
	builder.WriteString(machineTokenReleaseArg())
	if machineID != "" {
		builder.WriteString(" --machine-id " + shellQuote(machineID))
	}
	builder.WriteString(" --token-stdin")
	return builder.String()
}

// machineTokenComposeSnippet is a minimal Linux Docker agent service shaped
// like deploy/docker-compose.agent.yml, pre-filled with the hub URL, the
// one-time token, and (when set) the machine id.
func machineTokenComposeSnippet(hubURL, plaintext, machineID string) string {
	var builder strings.Builder
	builder.WriteString("# Save as deploy/docker-compose.agent.yml next to a Tokemon checkout.\n")
	builder.WriteString("# This file contains the machine token: treat it as a secret.\n")
	builder.WriteString("services:\n")
	builder.WriteString("  tokemon-agent:\n")
	builder.WriteString("    build:\n      context: ..\n")
	builder.WriteString("    command: [\"agent\"]\n")
	builder.WriteString("    user: \"${TOKEMON_UID:-65532}:${TOKEMON_GID:-65532}\"\n")
	builder.WriteString("    read_only: true\n")
	builder.WriteString("    security_opt:\n      - no-new-privileges:true\n")
	builder.WriteString("    cap_drop:\n      - ALL\n")
	builder.WriteString("    tmpfs:\n      - /tmp:rw,noexec,nosuid,size=16m\n")
	builder.WriteString("    environment:\n")
	fmt.Fprintf(&builder, "      TOKEMON_SERVER_URL: %s\n", strconv.Quote(hubURL))
	fmt.Fprintf(&builder, "      TOKEMON_INGEST_TOKEN: %s\n", strconv.Quote(plaintext))
	if machineID != "" {
		fmt.Fprintf(&builder, "      TOKEMON_MACHINE_ID: %s\n", strconv.Quote(machineID))
	}
	builder.WriteString("      TOKEMON_HOME: /home/tokemon\n")
	builder.WriteString("      TOKEMON_STATE: /state/state.db\n")
	builder.WriteString("    volumes:\n")
	builder.WriteString("      - agent-state:/state\n")
	builder.WriteString("      - ${HOME}/.claude:/home/tokemon/.claude:ro\n")
	builder.WriteString("      - ${HOME}/.codex:/home/tokemon/.codex:ro\n")
	builder.WriteString("      - ${HOME}/.local/share/opencode:/home/tokemon/.local/share/opencode:ro\n")
	builder.WriteString("    restart: unless-stopped\n")
	builder.WriteString("volumes:\n  agent-state:\n")
	return builder.String()
}
