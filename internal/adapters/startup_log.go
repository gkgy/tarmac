package adapters

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	startupLogMaxBytes  = 2048
	startupLogHeadBytes = 1024
	startupLogTailBytes = 1024
)

var (
	// HTTP Authorization headers (e.g. "Authorization: Bearer <tok>", "Authorization: Basic <cred>", JSON `"Authorization": "Bearer ..."`).
	redactAuthHeaderRe = regexp.MustCompile(`(?i)(\bAuthorization["']?[ \t]*:[ \t]*["']?)(?:(Bearer|Basic|Token)[ \t]+)?([^\s"',;}\]\r\n]+)`)

	// Standalone Bearer tokens anywhere in stderr.
	redactBearerRe = regexp.MustCompile(`(?i)\b(Bearer)[ \t]+([^\s"',;}\]\r\n]+)`)

	// CLI sensitive flags with inline "=value" or separate " value" (skipping next token if it starts with "--").
	redactCLIFlagEqRe  = regexp.MustCompile(`(?i)(--(?:api[-_]key|hf[-_]token|auth[-_]token|access[-_]token|token|secret|password|bearer)=["']?)([^\s"',;}\]\r\n]+)`)
	redactCLIFlagSpcRe = regexp.MustCompile(`(?i)(--(?:api[-_]key|hf[-_]token|auth[-_]token|access[-_]token|token|secret|password|bearer)[ \t]+)(["']?)([^\s"',;}\]\r\n]+)`)

	// Well-known API key / token prefixes.
	redactKnownTokenRe = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|hf_[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9_]{8,}|xox[baprs]-[A-Za-z0-9-]{8,}|AKIA[0-9A-Z]{12,})`)

	// Key/value secret assignments (`=`, `:`) without over-redacting benign counters like max_tokens or prompt_tokens.
	redactKeyValRe = regexp.MustCompile(`(?i)(^|[\s,{(\["'])([A-Za-z0-9_-]*(?:api[-_]?key|secret|password|passwd|auth[-_]?token|access[-_]?token|hf[-_]?token|bearer[-_]?token)|token)(["']?[ \t]*[:=][ \t]*["']?)([^\s"',;}\])\r\n]+)`)

	// Local user home and external volume absolute paths (supports Unicode volume/user names).
	redactMacUserPathRe   = regexp.MustCompile(`(/Users/)([^/\s"'(),;:\r\n]+)`)
	redactLinuxUserPathRe = regexp.MustCompile(`(/home/)([^/\s"'(),;:\r\n]+)`)
	redactVolumePathRe    = regexp.MustCompile(`(/Volumes/)([^/\s"'(),;:\r\n]+)`)
	redactWinUserBackRe   = regexp.MustCompile(`([A-Za-z]:\\Users\\)([^\\/\s"'(),;:\r\n]+)`)
	redactWinUserFwdRe    = regexp.MustCompile(`([A-Za-z]:/Users/)([^\\/\s"'(),;:\r\n]+)`)
)

// SanitizeStartupLog deterministically redacts credentials, auth headers, CLI secret flags,
// key/value secrets, and personal home/volume paths before truncation or display.
func SanitizeStartupLog(raw string) string {
	if raw == "" {
		return ""
	}
	s := raw

	s = redactAuthHeaderRe.ReplaceAllStringFunc(s, func(match string) string {
		parts := redactAuthHeaderRe.FindStringSubmatch(match)
		if len(parts) < 4 {
			return match
		}
		if parts[2] != "" {
			return parts[1] + parts[2] + " [REDACTED]"
		}
		return parts[1] + "[REDACTED]"
	})

	s = redactBearerRe.ReplaceAllString(s, "${1} [REDACTED]")
	s = redactCLIFlagEqRe.ReplaceAllString(s, "${1}[REDACTED]")

	s = redactCLIFlagSpcRe.ReplaceAllStringFunc(s, func(match string) string {
		parts := redactCLIFlagSpcRe.FindStringSubmatch(match)
		if len(parts) < 4 {
			return match
		}
		// Do not swallow an adjacent long option like "--api-key --port 8080".
		if parts[2] == "" && strings.HasPrefix(parts[3], "--") {
			return match
		}
		return parts[1] + parts[2] + "[REDACTED]"
	})

	s = redactKnownTokenRe.ReplaceAllString(s, "[REDACTED]")
	s = redactKeyValRe.ReplaceAllString(s, "${1}${2}${3}[REDACTED]")

	s = redactMacUserPathRe.ReplaceAllString(s, "${1}<redacted>")
	s = redactLinuxUserPathRe.ReplaceAllString(s, "${1}<redacted>")
	s = redactVolumePathRe.ReplaceAllString(s, "${1}<redacted>")
	s = redactWinUserBackRe.ReplaceAllString(s, "${1}<redacted>")
	s = redactWinUserFwdRe.ReplaceAllString(s, "${1}<redacted>")

	return s
}

// FormatStartupLog redacts sensitive data first, then retains full logs up to 2048 bytes
// or returns UTF-8 safe head 1KB + truncation marker + tail 1KB so both first-line flag errors
// and final fatal tracebacks stay visible.
func FormatStartupLog(raw string) string {
	sanitized := strings.TrimSpace(SanitizeStartupLog(raw))
	if len(sanitized) <= startupLogMaxBytes {
		return sanitized
	}

	headEnd := startupLogHeadBytes
	for headEnd > 0 && startupLogHeadBytes-headEnd < utf8.UTFMax && !utf8.RuneStart(sanitized[headEnd]) {
		headEnd--
	}

	tailStart := len(sanitized) - startupLogTailBytes
	for tailStart < len(sanitized) && tailStart-(len(sanitized)-startupLogTailBytes) < utf8.UTFMax && !utf8.RuneStart(sanitized[tailStart]) {
		tailStart++
	}

	if tailStart <= headEnd {
		return sanitized
	}
	omitted := tailStart - headEnd
	return sanitized[:headEnd] + fmt.Sprintf("\n... [truncated %d bytes] ...\n", omitted) + sanitized[tailStart:]
}
