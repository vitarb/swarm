package ui

import (
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"html"
	"io/fs"
	"strings"
)

//go:embed assets/index.html assets/*.css assets/*.js
var assets embed.FS

// Markers in index.html that assemble replaces.
const (
	markCSS     = "/*CSS*/"
	markJS      = "/*JS*/"
	markVersion = "{{version}}"
)

func readAsset(name string) string {
	data, err := assets.ReadFile("assets/" + name)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// Embed each view inside the dashboard's scope. Keep the page self-contained
// and test the same script the browser receives, without a separate bundler.
func viewAssets(ext, main string) string {
	paths, err := fs.Glob(assets, "assets/*."+ext)
	if err != nil {
		panic(err)
	}
	var b strings.Builder
	for _, path := range paths {
		if name := strings.TrimPrefix(path, "assets/"); name != main {
			b.WriteString(readAsset(name))
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func script() string {
	return strings.Replace(readAsset("app.js"), "/*VIEWS*/", viewAssets("js", "app.js"), 1)
}

// assemble builds the one page with its stylesheet and script inline, and a
// Content-Security-Policy that allows exactly those two blocks by hash and
// nothing from anywhere else. The page talks only to its own origin.
func assemble(version string) (page []byte, csp string) {
	css, js := readAsset("style.css")+"\n"+viewAssets("css", "style.css"), script()
	doc := readAsset("index.html")
	doc = strings.Replace(doc, markCSS, css, 1)
	doc = strings.Replace(doc, markJS, js, 1)
	doc = strings.Replace(doc, markVersion, html.EscapeString(version), 1)
	csp = strings.Join([]string{
		"default-src 'none'",
		"script-src '" + hash(js) + "'",
		"style-src '" + hash(css) + "'",
		"connect-src 'self'",
		"img-src 'self' data:",
		"base-uri 'none'",
		"form-action 'none'",
		"frame-ancestors 'none'",
	}, "; ")
	return []byte(doc), csp
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256-" + base64.StdEncoding.EncodeToString(sum[:])
}
