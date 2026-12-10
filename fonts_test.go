// Copyright 2026 The pdf Authors
// SPDX-License-Identifier: Apache-2.0

package pdf

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/carlos7ags/folio/core"
	"github.com/carlos7ags/folio/reader"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/goitalic"
	"golang.org/x/image/font/gofont/goregular"
)

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func makeSyntheticSFNTWithTable(tag string) []byte {
	// 12-byte SFNT header + 16-byte table record + 4-byte dummy table body.
	buf := make([]byte, 32)
	binary.BigEndian.PutUint32(buf[0:4], 0x00010000)
	binary.BigEndian.PutUint16(buf[4:6], 1)
	copy(buf[12:16], tag)
	binary.BigEndian.PutUint32(buf[20:24], 28)
	binary.BigEndian.PutUint32(buf[24:28], 4)
	return buf
}

func assertAllPDFFontsEmbedded(t *testing.T, pdfBytes []byte) {
	t.Helper()
	r, err := reader.Parse(pdfBytes)
	if err != nil {
		t.Fatalf("reader.Parse: %v", err)
	}
	if r.PageCount() == 0 {
		t.Fatalf("expected at least 1 page")
	}

	hasEmbeddedStream := func(descObj core.PdfObject) bool {
		resolved, err := r.ResolveObject(descObj)
		if err != nil {
			return false
		}
		desc, ok := resolved.(*core.PdfDictionary)
		if !ok {
			return false
		}
		return desc.Get("FontFile") != nil || desc.Get("FontFile2") != nil || desc.Get("FontFile3") != nil
	}

	fontCount := 0
	for i := 0; i < r.PageCount(); i++ {
		page, err := r.Page(i)
		if err != nil {
			t.Fatalf("page %d: %v", i, err)
		}
		res, err := page.Resources()
		if err != nil || res == nil {
			continue
		}
		fontsObj := res.Get("Font")
		if fontsObj == nil {
			continue
		}
		resolvedFonts, err := r.ResolveObject(fontsObj)
		if err != nil {
			t.Fatalf("resolve page %d /Font: %v", i, err)
		}
		fontsDict, ok := resolvedFonts.(*core.PdfDictionary)
		if !ok {
			continue
		}
		for _, entry := range fontsDict.Entries {
			name := ""
			if entry.Key != nil {
				name = entry.Key.Value
			}
			ref := entry.Value
			fontCount++
			resolvedFont, err := r.ResolveObject(ref)
			if err != nil {
				t.Fatalf("resolve font %s: %v", name, err)
			}
			fDict, ok := resolvedFont.(*core.PdfDictionary)
			if !ok {
				t.Fatalf("font %s is %T, want *core.PdfDictionary", name, resolvedFont)
			}
			subtypeObj := fDict.Get("Subtype")
			subtype, _ := subtypeObj.(*core.PdfName)
			if subtype != nil && subtype.Value == "Type0" {
				descArrObj := fDict.Get("DescendantFonts")
				resolvedArr, err := r.ResolveObject(descArrObj)
				if err != nil {
					t.Fatalf("font %s resolve /DescendantFonts: %v", name, err)
				}
				arr, ok := resolvedArr.(*core.PdfArray)
				if !ok || arr.Len() == 0 {
					t.Fatalf("font %s missing /DescendantFonts", name)
				}
				descFontObj, err := r.ResolveObject(arr.At(0))
				if err != nil {
					t.Fatalf("font %s resolve descendant font: %v", name, err)
				}
				descFont, ok := descFontObj.(*core.PdfDictionary)
				if !ok {
					t.Fatalf("font %s descendant is %T, want *core.PdfDictionary", name, descFontObj)
				}
				if !hasEmbeddedStream(descFont.Get("FontDescriptor")) {
					t.Errorf("Type0 font %s (%v) has no embedded font stream", name, fDict.Get("BaseFont"))
				}
				continue
			}

			if !hasEmbeddedStream(fDict.Get("FontDescriptor")) {
				t.Errorf("font %s (%v) is unembedded", name, fDict.Get("BaseFont"))
			}
		}
	}

	if fontCount == 0 {
		t.Fatalf("expected at least one font on generated PDF pages")
	}
}

func TestDiscoverSystemFonts_AlpineAndSymlinkLayouts(t *testing.T) {
	root := t.TempDir()
	// Alpine-style layout for DejaVu and symlinked subdirectory for Liberation.
	dejavuReg := filepath.Join(root, "ttf-dejavu", "DejaVuSans.ttf")
	dejavuOblique := filepath.Join(root, "ttf-dejavu", "DejaVuSans-Oblique.ttf")
	writeTestFile(t, dejavuReg, goregular.TTF)
	writeTestFile(t, dejavuOblique, goitalic.TTF)

	cfg, src := discoverSystemFontsWith([]string{root}, nil)
	if src != "system-dir" {
		t.Fatalf("source = %q, want %q", src, "system-dir")
	}
	if cfg.Regular != dejavuReg {
		t.Errorf("Regular = %q, want %q", cfg.Regular, dejavuReg)
	}
	if cfg.Italic != dejavuOblique {
		t.Errorf("Italic = %q, want %q", cfg.Italic, dejavuOblique)
	}
	if cfg.Bold != dejavuReg {
		t.Errorf("Bold = %q, want fallback to Regular %q", cfg.Bold, dejavuReg)
	}

	// Symlinked directory holding higher-priority Liberation Sans + symlink cycle.
	realLibDir := filepath.Join(t.TempDir(), "liberation-real")
	libReg := filepath.Join(realLibDir, "LiberationSans-Regular.ttf")
	libBold := filepath.Join(realLibDir, "LiberationSans-Bold.ttf")
	writeTestFile(t, libReg, goregular.TTF)
	writeTestFile(t, libBold, gobold.TTF)

	if err := os.Symlink(realLibDir, filepath.Join(root, "liberation")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	// Self-loop symlink should not hang or crash directory walk.
	_ = os.Symlink(root, filepath.Join(realLibDir, "loop"))
	// Broken symlink should be ignored cleanly.
	_ = os.Symlink(filepath.Join(root, "does-not-exist.ttf"), filepath.Join(root, "Broken.ttf"))

	cfg2, src2 := discoverSystemFontsWith([]string{root}, nil)
	if src2 != "system-dir" {
		t.Fatalf("source = %q, want %q", src2, "system-dir")
	}
	wantLibReg := filepath.Join(root, "liberation", "LiberationSans-Regular.ttf")
	wantLibBold := filepath.Join(root, "liberation", "LiberationSans-Bold.ttf")
	if cfg2.Regular != wantLibReg {
		t.Errorf("Regular = %q, want %q", cfg2.Regular, wantLibReg)
	}
	if cfg2.Bold != wantLibBold {
		t.Errorf("Bold = %q, want %q", cfg2.Bold, wantLibBold)
	}
}

func TestDiscoverSystemFonts_GenericSkipsVariableAndUnsuitable(t *testing.T) {
	root := t.TempDir()
	// Variable font (contains fvar SFNT table).
	writeTestFile(t, filepath.Join(root, "AnyVariable.ttf"), makeSyntheticSFNTWithTable("fvar"))
	// Corrupt font.
	writeTestFile(t, filepath.Join(root, "AAA_Corrupt.ttf"), []byte("not a font"))
	// Emoji / monospace fonts even though valid TTFs.
	writeTestFile(t, filepath.Join(root, "NotoColorEmoji.ttf"), goregular.TTF)
	writeTestFile(t, filepath.Join(root, "FooMono.ttf"), goregular.TTF)
	// Valid static proportional font.
	custom := filepath.Join(root, "MyCustomSans.ttf")
	writeTestFile(t, custom, goregular.TTF)

	cfg, src := discoverSystemFontsWith([]string{root}, func() (FontConfig, bool) {
		return FontConfig{}, false
	})
	if src != "system-generic" {
		t.Fatalf("source = %q, want %q", src, "system-generic")
	}
	if cfg.Regular != custom {
		t.Errorf("Regular = %q, want %q", cfg.Regular, custom)
	}
}

func TestDiscoverSystemFonts_FallbackToEmbeddedGoFonts(t *testing.T) {
	emptyDir := t.TempDir()
	cfg, src := discoverSystemFontsWith([]string{emptyDir}, func() (FontConfig, bool) {
		return FontConfig{}, false
	})
	if src != "embedded-gofont" {
		t.Fatalf("source = %q, want %q", src, "embedded-gofont")
	}
	want := embeddedGoFonts()
	if cfg != want {
		t.Errorf("embedded fallback config mismatch")
	}
	if !isFontDataURI(cfg.Regular) || !isFontDataURI(cfg.Medium) || !isFontDataURI(cfg.Bold) ||
		!isFontDataURI(cfg.Italic) || !isFontDataURI(cfg.BoldItalic) {
		t.Errorf("expected data URIs for all embedded variants")
	}
}

func TestResolveFontConfig_UseEmbeddedFontsAndOverrides(t *testing.T) {
	customBold := filepath.Join(t.TempDir(), "CustomBold.ttf")
	writeTestFile(t, customBold, gobold.TTF)

	cfg, err := resolveFontConfig(&PDFOptions{
		UseEmbeddedFonts: true,
		Fonts: FontConfig{
			Bold: customBold,
		},
	}, nil)
	if err != nil {
		t.Fatalf("resolveFontConfig: %v", err)
	}
	if !isFontDataURI(cfg.Regular) {
		t.Errorf("expected embedded data URI Regular, got %q", cfg.Regular)
	}
	if cfg.Bold != customBold {
		t.Errorf("Bold = %q, want %q", cfg.Bold, customBold)
	}
}

func TestCollectPrimaryFontFamilies(t *testing.T) {
	htmlDoc := `<!DOCTYPE html>
<html>
<head>
<style>
  body { font-family: "Avenir Next", Arial, sans-serif; }
  h1 { font-family: sans-serif; }
  span.kw { font-family: inherit; }
</style>
</head>
<body>
  <p style="font-family: 'CustomInline', sans-serif;">Hi <code>x</code></p>
</body>
</html>`

	got := collectPrimaryFontFamilies(htmlDoc)
	want := []string{"Avenir Next", "sans-serif", "CustomInline", "helvetica", "courier"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("collectPrimaryFontFamilies() = %v, want %v", got, want)
	}
}

func TestGeneratePDF_NoAndGenericFontFamilies_AllFontsEmbedded(t *testing.T) {
	cases := []struct {
		name string
		html string
	}{
		{
			name: "no_font_family",
			html: `<!DOCTYPE html><html><head><title>Plain</title></head><body><p>Hello <b>world</b> <i>italic</i></p></body></html>`,
		},
		{
			name: "generic_sans_serif_and_code",
			html: `<!DOCTYPE html><html><head><style>body { font-family: sans-serif; }</style></head><body><p>Hello <code>abc</code></p></body></html>`,
		},
	}

	for _, tc := range cases {
		for _, useEmbedded := range []bool{false, true} {
			mode := "system"
			if useEmbedded {
				mode = "embedded"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				payload := []byte(`{"ok":true}`)
				pdfBytes, err := GeneratePDF(tc.html, payload, &PDFOptions{
					UseEmbeddedFonts: useEmbedded,
				})
				if err != nil {
					t.Fatalf("GeneratePDF: %v", err)
				}
				assertAllPDFFontsEmbedded(t, pdfBytes)
			})
		}
	}
}
