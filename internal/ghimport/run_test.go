package ghimport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/PlayDay-iOS/repo/internal/testutil"
)

type fakeRelease struct {
	tag        string
	prerelease bool
	deb        []byte // nil = the asset download fails
}

func testDeb(version, description string) []byte {
	return testutil.BuildMinimalDeb([]testutil.Field{
		{Key: "Package", Value: "com.test.pkg"},
		{Key: "Version", Value: version},
		{Key: "Architecture", Value: "iphoneos-arm"},
		{Key: "Maintainer", Value: "Test <t@t.com>"},
		{Key: "Description", Value: description},
	})
}

func debName(version string) string { return "com.test.pkg_" + version + "_iphoneos-arm.deb" }

// newImportRepo serves releases from a fake GitHub API and lays out a
// stable+beta repository. Tests using it must not run in parallel: Run has no
// transport seam, so http.DefaultTransport is swapped for the server's.
func newImportRepo(t *testing.T, releases []fakeRelease, stable, beta map[string][]byte) Options {
	t.Helper()

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/TestOrg/tweak/releases", func(w http.ResponseWriter, r *http.Request) {
		var body []map[string]any
		for _, rel := range releases {
			body = append(body, map[string]any{
				"tag_name":   rel.tag,
				"prerelease": rel.prerelease,
				"assets":     []map[string]any{{"name": rel.tag + ".deb", "browser_download_url": srv.URL + "/dl/" + rel.tag}},
			})
		}
		json.NewEncoder(w).Encode(body)
	})
	mux.HandleFunc("GET /dl/{tag}", func(w http.ResponseWriter, r *http.Request) {
		for _, rel := range releases {
			if rel.tag == r.PathValue("tag") && rel.deb != nil {
				w.Write(rel.deb)
				return
			}
		}
		http.NotFound(w, r)
	})
	srv = httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	orig := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = orig })

	root := t.TempDir()
	write := func(path string, data []byte) {
		t.Helper()
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("repo.toml", []byte(`
[repo]
name = "Test"
url  = "https://example.com/repo/"
[metadata]
suites = ["stable", "beta"]
[github]
org_name = "TestOrg"
`))
	write("allow.txt", []byte("tweak\n"))
	write("pool/stable/main/.gitkeep", nil)
	write("pool/beta/main/.gitkeep", nil)
	for name, data := range stable {
		write("pool/stable/main/"+name, data)
	}
	for name, data := range beta {
		write("pool/beta/main/"+name, data)
	}

	return Options{
		RootDir:       root,
		ConfigPath:    filepath.Join(root, "repo.toml"),
		AllowlistPath: filepath.Join(root, "allow.txt"),
		Token:         "x",
		APIBase:       srv.URL,
	}
}

func assertPool(t *testing.T, root, suite string, want ...string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(root, "pool", suite, "main", "*.deb"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range matches {
		got = append(got, filepath.Base(m))
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("pool/%s:\n got %s\nwant %s", suite, strings.Join(got, " "), strings.Join(want, " "))
	}
	if _, err := os.Stat(filepath.Join(root, "pool", suite, "main", ".gitkeep")); err != nil {
		t.Errorf("pool/%s placeholder: %v", suite, err)
	}
}

func TestRun_SuiteDecidesReleaseKind(t *testing.T) {
	for suite, want := range map[string]string{"": "1", "stable": "1", "beta": "2"} {
		opts := newImportRepo(t, []fakeRelease{
			{"v2", true, testDeb("2", "d")},
			{"v1", false, testDeb("1", "d")},
		}, nil, nil)
		opts.Suite = suite
		if err := Run(context.Background(), opts); err != nil {
			t.Fatal(err)
		}
		if suite == "beta" {
			assertPool(t, opts.RootDir, "beta", debName(want))
			assertPool(t, opts.RootDir, "stable")
		} else {
			assertPool(t, opts.RootDir, "stable", debName(want))
			assertPool(t, opts.RootDir, "beta")
		}
	}
}

func TestRun_PromotionMovesPackageOutOfOverlay(t *testing.T) {
	for name, betaDeb := range map[string][]byte{
		"same asset":    testDeb("2", "d"),
		"rebuilt asset": testDeb("2", "built before promotion"),
	} {
		t.Run(name, func(t *testing.T) {
			opts := newImportRepo(t, []fakeRelease{
				{"v3", true, testDeb("3", "d")},
				{"v2", false, testDeb("2", "d")},
			}, nil, map[string][]byte{debName("2"): betaDeb, debName("3"): testDeb("3", "d")})
			if err := Run(context.Background(), opts); err != nil {
				t.Fatal(err)
			}
			assertPool(t, opts.RootDir, "stable", debName("2"))
			assertPool(t, opts.RootDir, "beta", debName("3"))
		})
	}
}

func TestRun_FailedDownloadKeepsOverlayCopy(t *testing.T) {
	opts := newImportRepo(t, []fakeRelease{{"v2", false, nil}},
		nil, map[string][]byte{debName("2"): testDeb("2", "d")})
	if err := Run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	assertPool(t, opts.RootDir, "stable")
	assertPool(t, opts.RootDir, "beta", debName("2"))
}

func TestRun_PrunesDuplicatesNoReleaseMentions(t *testing.T) {
	d := testDeb("1", "d")
	opts := newImportRepo(t, nil,
		map[string][]byte{debName("1"): d}, map[string][]byte{"added-by-hand.deb": d})
	if err := Run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	assertPool(t, opts.RootDir, "stable", debName("1"))
	assertPool(t, opts.RootDir, "beta")
}

func TestRun_DemotedReleaseStaysOutOfOverlay(t *testing.T) {
	d := testDeb("1", "d")
	opts := newImportRepo(t, []fakeRelease{{"v1", true, d}}, map[string][]byte{debName("1"): d}, nil)
	opts.Suite = "beta"
	if err := Run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	assertPool(t, opts.RootDir, "stable", debName("1"))
	assertPool(t, opts.RootDir, "beta")
}

func TestRun_PruneAndSymlinks(t *testing.T) {
	d1, d2 := testDeb("1", "d"), testDeb("2", "d")
	opts := newImportRepo(t, nil,
		map[string][]byte{debName("1"): d1}, map[string][]byte{debName("2"): d2})
	stable := filepath.Join(opts.RootDir, "pool", "stable", "main")
	beta := filepath.Join(opts.RootDir, "pool", "beta", "main")
	// 1: overlay links to primary, so the link goes. 2: primary links to the
	// overlay, so removing the target would lose the package.
	if err := os.Symlink("../../stable/main/"+debName("1"), filepath.Join(beta, debName("1"))); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../beta/main/"+debName("2"), filepath.Join(stable, debName("2"))); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	assertPool(t, opts.RootDir, "stable", debName("1"), debName("2"))
	assertPool(t, opts.RootDir, "beta", debName("2"))
	if _, err := os.Stat(filepath.Join(stable, debName("1"))); err != nil {
		t.Errorf("symlink target must survive: %v", err)
	}
}
