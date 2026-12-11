package transcripts

import (
	"path"
	"strings"
)

// Filter is a project/path allowlist and denylist matcher for transcript
// capture. Patterns match case-insensitively against a session's project
// name and project path. A pattern matches a value when it is exactly equal,
// equal to the value's base name, a directory prefix of the value, or a glob
// (containing '*') matched against the full value or its base name.
//
// Denylist matches always win. When the allowlist is non-empty, a session
// must match at least one allow pattern (against project or path) to pass.
// With an empty allowlist, everything not denied passes.
type Filter struct {
	AllowProjects []string
	DenyProjects  []string
	AllowPaths    []string
	DenyPaths     []string
}

// AllowedSession reports whether the session passes the filter.
func (f Filter) AllowedSession(session Session) bool {
	return f.Allowed(session.Project, session.ProjectPath)
}

// Allowed reports whether a (project, path) pair passes the filter.
func (f Filter) Allowed(project, pathValue string) bool {
	values := []string{project, pathValue}
	if matchesAny(f.DenyProjects, values) || matchesAny(f.DenyPaths, values) {
		return false
	}
	allow := append(append([]string{}, f.AllowProjects...), f.AllowPaths...)
	if len(allow) == 0 {
		return true
	}
	return matchesAny(allow, values)
}

func matchesAny(patterns, values []string) bool {
	for _, pattern := range patterns {
		for _, value := range values {
			if matchPattern(pattern, value) {
				return true
			}
		}
	}
	return false
}

func matchPattern(pattern, value string) bool {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	value = strings.ToLower(strings.TrimSpace(value))
	if pattern == "" || value == "" {
		return false
	}
	if pattern == value {
		return true
	}
	base := path.Base(strings.ReplaceAll(value, "\\", "/"))
	if pattern == base {
		return true
	}
	if strings.Contains(pattern, "*") {
		if ok, err := path.Match(pattern, value); err == nil && ok {
			return true
		}
		if ok, err := path.Match(pattern, base); err == nil && ok {
			return true
		}
		return false
	}
	trimmed := strings.TrimSuffix(pattern, "/")
	if strings.HasPrefix(value, trimmed+"/") {
		return true
	}
	return false
}
