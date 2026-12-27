package webui

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"fmt"
	"strings"
)

//go:embed static/dashboard.html
var DashboardHTML string

//go:embed static/SKILL.md
var SkillMarkdown []byte

func inlineHash(html, tag string) string {
	open := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	start := strings.Index(html, open)
	if start < 0 {
		return "'none'"
	}
	rest := html[start+len(open):]
	end := strings.Index(rest, closeTag)
	if end < 0 {
		return "'none'"
	}
	sum := sha256.Sum256([]byte(rest[:end]))
	return fmt.Sprintf("'sha256-%s'", base64.StdEncoding.EncodeToString(sum[:]))
}

var DashboardCSP = fmt.Sprintf(
	"default-src 'none'; script-src %s; style-src %s; "+
		"connect-src 'self'; img-src 'self' blob:; media-src 'self' blob:; "+
		"frame-ancestors 'none'; base-uri 'none'; form-action 'self'",
	inlineHash(DashboardHTML, "script"),
	inlineHash(DashboardHTML, "style"),
)
