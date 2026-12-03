package router

import "strings"

// Model-name patterns are shared by three allow-lists (design §6): a mapping's
// wildcard model_name ("*" or a trailing-star prefix such as "glm-*"), a plan
// pool provider's wildcard_allowlist, and an API key's allowed_models. One
// matcher keeps their semantics identical.

// MatchModelPattern reports whether name matches pattern: exactly, as the
// global "*", or as a single trailing-star prefix ("glm-*" matches "glm-5").
// A star anywhere else makes the pattern an ordinary literal, so "gl*m" only
// matches a model literally named "gl*m". Model names are case-sensitive.
func MatchModelPattern(pattern, name string) bool {
	if pattern == "*" {
		return true
	}
	if IsWildcardModelName(pattern) {
		return strings.HasPrefix(name, pattern[:len(pattern)-1])
	}
	return pattern == name
}

// IsWildcardModelName reports whether pattern is "*" or "prefix*".
func IsWildcardModelName(pattern string) bool {
	return strings.HasSuffix(pattern, "*") && strings.Count(pattern, "*") == 1
}
