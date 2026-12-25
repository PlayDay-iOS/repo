package ghimport

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/PlayDay-iOS/repo/internal/fileutil"
	"github.com/google/go-github/v84/github"
)

// testLogger returns a discard logger for tests across the ghimport package.
func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestCollectDebAssets_FiltersCorrectly(t *testing.T) {
	t.Parallel()
	releases := []*github.RepositoryRelease{
		{
			TagName:    github.Ptr("v1.0"),
			Draft:      github.Ptr(false),
			Prerelease: github.Ptr(false),
			Assets: []*github.ReleaseAsset{
				{Name: github.Ptr("tweak.deb"), BrowserDownloadURL: github.Ptr("https://example.com/tweak.deb")},
				{Name: github.Ptr("readme.md"), BrowserDownloadURL: github.Ptr("https://example.com/readme.md")},
			},
		},
		{
			TagName:    github.Ptr("v2.0-beta"),
			Draft:      github.Ptr(false),
			Prerelease: github.Ptr(true),
			Assets: []*github.ReleaseAsset{
				{Name: github.Ptr("tweak-beta.deb"), BrowserDownloadURL: github.Ptr("https://example.com/tweak-beta.deb")},
			},
		},
		{
			TagName:    github.Ptr("v0.1"),
			Draft:      github.Ptr(true),
			Prerelease: github.Ptr(false),
			Assets: []*github.ReleaseAsset{
				{Name: github.Ptr("draft.deb"), BrowserDownloadURL: github.Ptr("https://example.com/draft.deb")},
			},
		},
	}

	assets := collectDebAssets(releases, false)
	if len(assets) != 1 {
		t.Fatalf("expected 1 asset (no prereleases), got %d", len(assets))
	}
	if assets[0].name != "tweak.deb" {
		t.Errorf("expected tweak.deb, got %q", assets[0].name)
	}

	assets = collectDebAssets(releases, true)
	if len(assets) != 1 || assets[0].name != "tweak-beta.deb" {
		t.Fatalf("expected only tweak-beta.deb (prereleases only), got %v", assets)
	}
}

func TestCollectDebAssets_SkipsDrafts(t *testing.T) {
	t.Parallel()
	releases := []*github.RepositoryRelease{
		{
			TagName: github.Ptr("v1.0"),
			Draft:   github.Ptr(true),
			Assets: []*github.ReleaseAsset{
				{Name: github.Ptr("pkg.deb"), BrowserDownloadURL: github.Ptr("https://example.com/pkg.deb")},
			},
		},
	}
	if got := slices.Concat(collectDebAssets(releases, false), collectDebAssets(releases, true)); len(got) != 0 {
		t.Errorf("drafts should be skipped, got %d assets", len(got))
	}
}

func TestCollectDebAssets_SkipsNonHTTPS(t *testing.T) {
	t.Parallel()
	releases := []*github.RepositoryRelease{
		{
			TagName: github.Ptr("v1.0"),
			Draft:   github.Ptr(false),
			Assets: []*github.ReleaseAsset{
				{Name: github.Ptr("empty.deb"), BrowserDownloadURL: github.Ptr("")},
				{Name: github.Ptr("plain.deb"), BrowserDownloadURL: github.Ptr("http://example.com/plain.deb")},
				{Name: github.Ptr("ftp.deb"), BrowserDownloadURL: github.Ptr("ftp://example.com/ftp.deb")},
			},
		},
	}
	if got := collectDebAssets(releases, false); len(got) != 0 {
		t.Errorf("non-HTTPS URLs should be skipped, got %d assets", len(got))
	}
}

func TestContainsPathChars(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input string
		want  bool
	}{
		{"normal", false},
		{"com.example.pkg", false},
		{"single.dot", false},
		{"has..dots", false},
		{"has/slash", true},
		{"has\\backslash", true},
		{"has\x00null", true},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			t.Parallel()
			if got := containsPathChars(tc.input); got != tc.want {
				t.Errorf("containsPathChars(%q) = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}

func TestSanitizeFilename(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input, want string
	}{
		{"normal.deb", "normal.deb"},
		{"has spaces.deb", "has-spaces.deb"},
		{"special@#$.deb", "special---.deb"},
		{"under_score-dash.deb", "under_score-dash.deb"},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			t.Parallel()
			got := sanitizeFilename(tc.input)
			if got != tc.want {
				t.Errorf("sanitizeFilename(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestPlaceFile_FallsBackToCopyOnLinkError(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tmpPath := filepath.Join(tmpDir, "in.deb")
	destPath := filepath.Join(tmpDir, "out.deb")
	if err := os.WriteFile(tmpPath, []byte("payload"), 0644); err != nil {
		t.Fatal(err)
	}

	placer := filePlacer{
		link: func(oldname, newname string) error {
			return os.ErrPermission
		},
		copyExclusive: fileutil.CopyFileExclusive,
	}

	result := placeFile(testLogger(), tmpPath, destPath, "out.deb", placer)
	if result != assetAdded {
		t.Fatalf("expected assetAdded, got %v", result)
	}
	if _, err := os.Stat(destPath); err != nil {
		t.Fatalf("expected destination file to exist: %v", err)
	}
}

func TestPlaceFile_ExistingDifferentContentRejected(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tmpPath := filepath.Join(tmpDir, "in.deb")
	destPath := filepath.Join(tmpDir, "out.deb")
	if err := os.WriteFile(tmpPath, []byte("new-content"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destPath, []byte("old-content"), 0644); err != nil {
		t.Fatal(err)
	}

	if got := placeFile(testLogger(), tmpPath, destPath, "out.deb", defaultPlacer); got != assetRejected {
		t.Fatalf("expected assetRejected, got %v", got)
	}
}

func TestPlaceFile_ExistingSameContentSkipped(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	tmpPath := filepath.Join(tmpDir, "in.deb")
	destPath := filepath.Join(tmpDir, "out.deb")
	if err := os.WriteFile(tmpPath, []byte("same"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destPath, []byte("same"), 0644); err != nil {
		t.Fatal(err)
	}

	if got := placeFile(testLogger(), tmpPath, destPath, "out.deb", defaultPlacer); got != assetSkipped {
		t.Fatalf("expected assetSkipped, got %v", got)
	}
}
