package handlers

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The theme ids in themes.css (palettes), themes.js (admin/account picker) and
// the web client's lib/theme.ts must stay in sync.
func TestThemeIDsInSync(t *testing.T) {
	css, err := staticAssets.ReadFile("static/themes.css")
	if err != nil {
		t.Fatal(err)
	}
	js, err := staticAssets.ReadFile("static/themes.js")
	if err != nil {
		t.Fatal(err)
	}
	ids := func(re string, src []byte) []string {
		var out []string
		for _, m := range regexp.MustCompile(re).FindAllSubmatch(src, -1) {
			out = append(out, string(m[1]))
		}
		sort.Strings(out)
		return out
	}
	cssIDs := ids(`data-theme='([a-z]+)'`, css)
	jsIDs := ids(`id: '([a-z]+)'`, js)
	if strings.Join(cssIDs, ",") != strings.Join(jsIDs, ",") {
		t.Fatalf("themes.css ids %v != themes.js ids %v", cssIDs, jsIDs)
	}
	if web, err := os.ReadFile("../../web/src/lib/theme.ts"); err == nil {
		if webIDs := ids(`id: '([a-z]+)'`, web); strings.Join(webIDs, ",") != strings.Join(cssIDs, ",") {
			t.Fatalf("web theme.ts ids %v != themes.css ids %v", webIDs, cssIDs)
		}
	}
}

func TestThemedShellsLoadSharedThemes(t *testing.T) {
	for _, f := range []string{"admin_templates/base.html", "admin_templates/login.html", "admin_templates/register.html"} {
		b, _ := adminTemplates.ReadFile(f)
		assertThemeLinks(t, f, string(b))
	}
	b, _ := accountTemplatesFS.ReadFile("account_templates/base.html")
	assertThemeLinks(t, "account_templates/base.html", string(b))
}

func assertThemeLinks(t *testing.T, name, src string) {
	t.Helper()
	for _, want := range []string{`{{staticURL "themes.css"}}`, `{{staticURL "themes.js"}}`} {
		if !strings.Contains(src, want) {
			t.Errorf("%s missing %s", name, want)
		}
	}
}
