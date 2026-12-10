// Copyright 2026 The pdf Authors
// SPDX-License-Identifier: Apache-2.0

package pdf

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	foliofont "github.com/carlos7ags/folio/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/gobolditalic"
	"golang.org/x/image/font/gofont/goitalic"
	"golang.org/x/image/font/gofont/gomedium"
	"golang.org/x/image/font/gofont/goregular"
)

// FontConfig specifies filesystem paths (or data: URIs) to static
// TrueType/OpenType fonts embedded into generated PDFs for PDF/A conformance
// and Unicode support.
type FontConfig struct {
	Regular    string
	Medium     string
	Bold       string
	Italic     string
	BoldItalic string
}

const (
	maxFontWalkDepth = 8
	maxFontFileBytes = 64 << 20
	fcMatchTimeout   = 2 * time.Second
)

var (
	fontFamilyDeclRe   = regexp.MustCompile(`(?i)font-family\s*:\s*([^;}{]+)`)
	inlineStyleAttrRe  = regexp.MustCompile(`(?is)\bstyle\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	cssFontKeywords    = map[string]bool{
		"inherit":      true,
		"initial":      true,
		"unset":        true,
		"revert":       true,
		"revert-layer": true,
	}
	embeddedGoFontOnce sync.Once
	embeddedGoFontCfg  FontConfig
)

type fontFamilySpec struct {
	regular    []string
	medium     []string
	bold       []string
	italic     []string
	boldItalic []string
}

var preferredFontFamilies = []fontFamilySpec{
	// Ubuntu static TTF family.
	{
		regular:    []string{"ubuntu-r.ttf"},
		medium:     []string{"ubuntu-m.ttf"},
		bold:       []string{"ubuntu-b.ttf"},
		italic:     []string{"ubuntu-ri.ttf"},
		boldItalic: []string{"ubuntu-bi.ttf"},
	},
	// Liberation Sans.
	{
		regular:    []string{"liberationsans-regular.ttf"},
		bold:       []string{"liberationsans-bold.ttf"},
		italic:     []string{"liberationsans-italic.ttf"},
		boldItalic: []string{"liberationsans-bolditalic.ttf"},
	},
	// Noto Sans.
	{
		regular:    []string{"notosans-regular.ttf"},
		medium:     []string{"notosans-medium.ttf"},
		bold:       []string{"notosans-bold.ttf"},
		italic:     []string{"notosans-italic.ttf"},
		boldItalic: []string{"notosans-bolditalic.ttf"},
	},
	// DejaVu Sans.
	{
		regular:    []string{"dejavusans.ttf"},
		bold:       []string{"dejavusans-bold.ttf"},
		italic:     []string{"dejavusans-oblique.ttf"},
		boldItalic: []string{"dejavusans-boldoblique.ttf"},
	},
	// Inter.
	{
		regular:    []string{"inter-regular.ttf"},
		medium:     []string{"inter-medium.ttf"},
		bold:       []string{"inter-bold.ttf"},
		italic:     []string{"inter-italic.ttf"},
		boldItalic: []string{"inter-bolditalic.ttf"},
	},
	// Roboto.
	{
		regular:    []string{"roboto-regular.ttf"},
		medium:     []string{"roboto-medium.ttf"},
		bold:       []string{"roboto-bold.ttf"},
		italic:     []string{"roboto-italic.ttf"},
		boldItalic: []string{"roboto-bolditalic.ttf"},
	},
	// FreeSans.
	{
		regular:    []string{"freesans.ttf"},
		bold:       []string{"freesansbold.ttf"},
		italic:     []string{"freesansoblique.ttf"},
		boldItalic: []string{"freesansboldoblique.ttf"},
	},
	// Arial (macOS & Windows).
	{
		regular:    []string{"arial.ttf"},
		bold:       []string{"arial bold.ttf", "arialbd.ttf"},
		italic:     []string{"arial italic.ttf", "ariali.ttf"},
		boldItalic: []string{"arial bold italic.ttf", "arialbi.ttf"},
	},
	// Verdana (macOS & Windows).
	{
		regular:    []string{"verdana.ttf"},
		bold:       []string{"verdana bold.ttf", "verdanab.ttf"},
		italic:     []string{"verdana italic.ttf", "verdanai.ttf"},
		boldItalic: []string{"verdana bold italic.ttf", "verdanaz.ttf"},
	},
	// Segoe UI (Windows).
	{
		regular:    []string{"segoeui.ttf"},
		bold:       []string{"segoeuib.ttf"},
		italic:     []string{"segoeuii.ttf"},
		boldItalic: []string{"segoeuiz.ttf"},
	},
}

var genericSkipAlwaysTokens = []string{
	"emoji", "symbol", "dingbat", "wingding", "webding",
	"math", "icon", "awesome", "mono", "code", "console",
	"terminal", "courier", "braille", "lastresort", "fallback",
	"naskh", "arabic", "hebrew", "cjk", "vf", "variable", "[",
}

var genericSkipWeightStyleTokens = []string{
	"bold", "italic", "oblique", "light", "thin", "black", "heavy", "condensed", "narrow",
}

func resolveFontConfig(opts *PDFOptions, log *slog.Logger) (FontConfig, error) {
	log = resolveLogger(log)
	if opts == nil {
		opts = &PDFOptions{}
	}
	override := opts.Fonts

	if override.Regular != "" {
		if !isFontDataURI(override.Regular) {
			if _, err := os.Stat(override.Regular); err != nil {
				return FontConfig{}, fmt.Errorf("pdf: font Regular %q: %w", override.Regular, err)
			}
		}
		resolved := fillFontVariants(override)
		log.Debug("pdf: resolved font config from caller override",
			"regular", describeFontSource(resolved.Regular),
			"medium", describeFontSource(resolved.Medium),
			"bold", describeFontSource(resolved.Bold),
			"italic", describeFontSource(resolved.Italic),
			"bold_italic", describeFontSource(resolved.BoldItalic),
		)
		return resolved, nil
	}

	if opts.UseEmbeddedFonts {
		resolved, merged := mergeVariantOverrides(embeddedGoFonts(), override)
		log.Debug("pdf: resolved font config",
			"source", "embedded-gofont",
			"variant_overrides", merged,
			"regular", describeFontSource(resolved.Regular),
			"medium", describeFontSource(resolved.Medium),
			"bold", describeFontSource(resolved.Bold),
			"italic", describeFontSource(resolved.Italic),
			"bold_italic", describeFontSource(resolved.BoldItalic),
		)
		return resolved, nil
	}

	discovered, source := discoverSystemFonts(opts.FontDirs)
	resolved, merged := mergeVariantOverrides(discovered, override)
	log.Debug("pdf: resolved font config",
		"source", source,
		"variant_overrides", merged,
		"regular", describeFontSource(resolved.Regular),
		"medium", describeFontSource(resolved.Medium),
		"bold", describeFontSource(resolved.Bold),
		"italic", describeFontSource(resolved.Italic),
		"bold_italic", describeFontSource(resolved.BoldItalic),
	)
	return resolved, nil
}

func mergeVariantOverrides(base, override FontConfig) (FontConfig, bool) {
	merged := false
	if override.Medium != "" {
		base.Medium = override.Medium
		merged = true
	}
	if override.Bold != "" {
		base.Bold = override.Bold
		merged = true
	}
	if override.Italic != "" {
		base.Italic = override.Italic
		merged = true
	}
	if override.BoldItalic != "" {
		base.BoldItalic = override.BoldItalic
		merged = true
	}
	return fillFontVariants(base), merged
}

func fillFontVariants(c FontConfig) FontConfig {
	if c.Medium == "" {
		c.Medium = c.Regular
	}
	if c.Bold == "" {
		c.Bold = c.Regular
	}
	if c.Italic == "" {
		c.Italic = c.Regular
	}
	if c.BoldItalic == "" {
		c.BoldItalic = c.Regular
	}
	return c
}

func discoverSystemFonts(extraDirs []string) (FontConfig, string) {
	dirs := make([]string, 0, len(extraDirs)+4)
	for _, d := range extraDirs {
		if d != "" {
			dirs = append(dirs, d)
		}
	}
	dirs = append(dirs, defaultSystemFontDirs()...)
	return discoverSystemFontsWith(dirs, discoverWithFontconfig)
}

func discoverSystemFontsWith(dirs []string, fcMatch func() (FontConfig, bool)) (FontConfig, string) {
	byName, allFiles := indexFontFiles(dirs)

	if cfg, ok := matchPreferredFontFamily(byName); ok {
		return cfg, "system-dir"
	}

	if fcMatch != nil {
		if cfg, ok := fcMatch(); ok {
			return cfg, "fc-match"
		}
	}

	if cfg, ok := discoverGenericStaticFont(allFiles); ok {
		return cfg, "system-generic"
	}

	return embeddedGoFonts(), "embedded-gofont"
}

func defaultSystemFontDirs() []string {
	switch runtime.GOOS {
	case "windows":
		var dirs []string
		winDir := os.Getenv("WINDIR")
		if winDir == "" {
			winDir = `C:\Windows`
		}
		dirs = append(dirs, filepath.Join(winDir, "Fonts"))
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			dirs = append(dirs, filepath.Join(localAppData, "Microsoft", "Windows", "Fonts"))
		}
		return dirs
	case "darwin":
		dirs := []string{
			"/System/Library/Fonts/Supplemental",
			"/Library/Fonts",
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, "Library", "Fonts"))
		}
		return dirs
	default:
		dirs := []string{
			"/usr/share/fonts",
			"/usr/local/share/fonts",
		}
		if xdgData := os.Getenv("XDG_DATA_HOME"); xdgData != "" {
			dirs = append(dirs, filepath.Join(xdgData, "fonts"))
		} else if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, ".local", "share", "fonts"))
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, ".fonts"))
		}
		return dirs
	}
}

func indexFontFiles(dirs []string) (map[string]string, []string) {
	byName := make(map[string]string)
	var allFiles []string
	visitedDirs := make(map[string]bool)

	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if depth > maxFontWalkDepth {
			return
		}
		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			realDir = filepath.Clean(dir)
		}
		if visitedDirs[realDir] {
			return
		}
		info, err := os.Stat(realDir)
		if err != nil || !info.IsDir() {
			return
		}
		visitedDirs[realDir] = true

		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			fullPath := filepath.Join(dir, entry.Name())
			entryInfo, err := os.Stat(fullPath)
			if err != nil {
				// Skip broken symlinks and unreadable entries.
				continue
			}
			if entryInfo.IsDir() {
				walk(fullPath, depth+1)
				continue
			}
			ext := strings.ToLower(filepath.Ext(entry.Name()))
			if ext != ".ttf" && ext != ".otf" {
				continue
			}
			lowerName := strings.ToLower(entry.Name())
			if _, exists := byName[lowerName]; !exists {
				byName[lowerName] = fullPath
			}
			allFiles = append(allFiles, fullPath)
		}
	}

	for _, dir := range dirs {
		if dir != "" {
			walk(dir, 0)
		}
	}
	return byName, allFiles
}

func matchPreferredFontFamily(byName map[string]string) (FontConfig, bool) {
	pick := func(names []string) string {
		for _, name := range names {
			if path, ok := byName[name]; ok && isUsableStaticFont(path) {
				return path
			}
		}
		return ""
	}

	for _, spec := range preferredFontFamilies {
		regular := pick(spec.regular)
		if regular == "" {
			continue
		}
		out := FontConfig{
			Regular:    regular,
			Medium:     pick(spec.medium),
			Bold:       pick(spec.bold),
			Italic:     pick(spec.italic),
			BoldItalic: pick(spec.boldItalic),
		}
		return fillFontVariants(out), true
	}
	return FontConfig{}, false
}

func discoverWithFontconfig() (FontConfig, bool) {
	if runtime.GOOS == "windows" {
		return FontConfig{}, false
	}
	fcPath, err := exec.LookPath("fc-match")
	if err != nil {
		return FontConfig{}, false
	}

	query := func(pattern string) string {
		ctx, cancel := context.WithTimeout(context.Background(), fcMatchTimeout)
		defer cancel()
		out, err := exec.CommandContext(ctx, fcPath, "-f", "%{file}", pattern).Output()
		if err != nil {
			return ""
		}
		p := strings.TrimSpace(string(out))
		if !isUsableStaticFont(p) {
			return ""
		}
		return p
	}

	regular := query("sans-serif:style=Regular")
	if regular == "" {
		return FontConfig{}, false
	}
	out := FontConfig{
		Regular:    regular,
		Medium:     query("sans-serif:style=Medium"),
		Bold:       query("sans-serif:style=Bold"),
		Italic:     query("sans-serif:style=Italic"),
		BoldItalic: query("sans-serif:style=Bold Italic"),
	}
	return fillFontVariants(out), true
}

func discoverGenericStaticFont(allFiles []string) (FontConfig, bool) {
	hasAnyToken := func(name string, tokens []string) bool {
		for _, tok := range tokens {
			if strings.Contains(name, tok) {
				return true
			}
		}
		return false
	}

	// Pass 1: prefer neutral upright regular proportional fonts.
	for _, p := range allFiles {
		base := strings.ToLower(filepath.Base(p))
		if hasAnyToken(base, genericSkipAlwaysTokens) || hasAnyToken(base, genericSkipWeightStyleTokens) {
			continue
		}
		if isUsableStaticFont(p) {
			return fillFontVariants(FontConfig{Regular: p}), true
		}
	}

	// Pass 2: relax weight/style exclusions if only styled/weighted fonts exist.
	for _, p := range allFiles {
		base := strings.ToLower(filepath.Base(p))
		if hasAnyToken(base, genericSkipAlwaysTokens) {
			continue
		}
		if isUsableStaticFont(p) {
			return fillFontVariants(FontConfig{Regular: p}), true
		}
	}

	return FontConfig{}, false
}

func isUsableStaticFont(path string) bool {
	if !fileExists(path) {
		return false
	}
	ext := strings.ToLower(filepath.Ext(path))
	if ext != ".ttf" && ext != ".otf" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() == 0 || info.Size() > maxFontFileBytes {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	if hasSFNTTable(data, "fvar") {
		return false
	}
	_, err = foliofont.ParseFont(data)
	return err == nil
}

func hasSFNTTable(data []byte, tag string) bool {
	if len(data) < 12 || len(tag) != 4 {
		return false
	}
	magic := binary.BigEndian.Uint32(data[0:4])
	switch magic {
	case 0x00010000, // TrueType
		0x4F54544F, // "OTTO"
		0x74727565: // "true"
	default:
		return false
	}
	numTables := int(binary.BigEndian.Uint16(data[4:6]))
	tableEnd := 12 + numTables*16
	if tableEnd > len(data) {
		return false
	}
	for i := 0; i < numTables; i++ {
		off := 12 + i*16
		if string(data[off:off+4]) == tag {
			return true
		}
	}
	return false
}

func embeddedGoFonts() FontConfig {
	embeddedGoFontOnce.Do(func() {
		encode := func(ttf []byte) string {
			return "data:font/truetype;base64," + base64.StdEncoding.EncodeToString(ttf)
		}
		embeddedGoFontCfg = FontConfig{
			Regular:    encode(goregular.TTF),
			Medium:     encode(gomedium.TTF),
			Bold:       encode(gobold.TTF),
			Italic:     encode(goitalic.TTF),
			BoldItalic: encode(gobolditalic.TTF),
		}
	})
	return embeddedGoFontCfg
}

func isFontDataURI(src string) bool {
	return strings.HasPrefix(src, "data:")
}

func describeFontSource(src string) string {
	if isFontDataURI(src) {
		return "<embedded>"
	}
	return src
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func injectFontFacesCSS(htmlStr string, fonts FontConfig, log *slog.Logger) string {
	if fonts.Regular == "" {
		return htmlStr
	}
	log = resolveLogger(log)
	fonts = fillFontVariants(fonts)
	families := collectPrimaryFontFamilies(htmlStr)

	var css strings.Builder
	css.WriteString("<style>\n")
	for _, family := range families {
		writeFontFaceBlock(&css, family, 400, "normal", fonts.Regular)
		writeFontFaceBlock(&css, family, 500, "normal", fonts.Medium)
		writeFontFaceBlock(&css, family, 700, "normal", fonts.Bold)
		writeFontFaceBlock(&css, family, 400, "italic", fonts.Italic)
		writeFontFaceBlock(&css, family, 700, "italic", fonts.BoldItalic)
	}
	css.WriteString("</style>\n")

	log.Debug("pdf: injected @font-face CSS", "families", families, "regular", describeFontSource(fonts.Regular))

	if idx := findCaseInsensitive(htmlStr, "</head>"); idx >= 0 {
		return htmlStr[:idx] + css.String() + htmlStr[idx:]
	}
	return css.String() + htmlStr
}

func collectPrimaryFontFamilies(htmlStr string) []string {
	seen := make(map[string]bool)
	var families []string

	addFamily := func(raw string) {
		first := raw
		if idx := strings.IndexByte(first, ','); idx >= 0 {
			first = first[:idx]
		}
		first = strings.TrimSpace(first)
		first = strings.Trim(first, `"'`)
		if first == "" {
			return
		}
		lower := strings.ToLower(first)
		if cssFontKeywords[lower] || seen[lower] {
			return
		}
		seen[lower] = true
		families = append(families, first)
	}

	collectFromCSS := func(cssText string) {
		for _, m := range fontFamilyDeclRe.FindAllStringSubmatch(cssText, -1) {
			if len(m) >= 2 {
				addFamily(m[1])
			}
		}
	}

	lowerHTML := strings.ToLower(htmlStr)
	pos := 0
	for {
		start := strings.Index(lowerHTML[pos:], "<style")
		if start < 0 {
			break
		}
		gt := strings.IndexByte(lowerHTML[pos+start:], '>')
		if gt < 0 {
			break
		}
		bodyStart := pos + start + gt + 1
		endRel := strings.Index(lowerHTML[bodyStart:], "</style>")
		if endRel < 0 {
			break
		}
		collectFromCSS(htmlStr[bodyStart : bodyStart+endRel])
		pos = bodyStart + endRel + len("</style>")
	}

	for _, m := range inlineStyleAttrRe.FindAllStringSubmatch(htmlStr, -1) {
		if m[1] != "" {
			collectFromCSS(m[1])
		} else if m[2] != "" {
			collectFromCSS(m[2])
		}
	}

	// Ensure default fallback family "helvetica" (used by folio when HTML omits
	// font-family or when an element/@page margin box inherits default styling)
	// maps to an embedded TTF.
	addFamily("helvetica")
	if strings.Contains(lowerHTML, "<code") || strings.Contains(lowerHTML, "<pre") {
		addFamily("courier")
	}
	return families
}

func writeFontFaceBlock(sb *strings.Builder, family string, weight int, style, path string) {
	escapedPath := strings.ReplaceAll(path, `'`, `\'`)
	fmt.Fprintf(sb,
		"@font-face { font-family: '%s'; font-weight: %d; font-style: %s; src: url('%s'); }\n",
		family, weight, style, escapedPath,
	)
}

func findCaseInsensitive(haystack, needle string) int {
	return strings.Index(strings.ToLower(haystack), strings.ToLower(needle))
}
