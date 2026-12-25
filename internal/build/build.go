package build

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PlayDay-iOS/repo/internal/config"
	"github.com/PlayDay-iOS/repo/internal/deb"
	"github.com/PlayDay-iOS/repo/internal/depiction"
	"github.com/PlayDay-iOS/repo/internal/fileutil"
	"github.com/PlayDay-iOS/repo/internal/page"
	"github.com/PlayDay-iOS/repo/internal/repo"
)

// Options configures the build.
type Options struct {
	RootDir               string
	OutputDir             string
	DistDir               string
	ConfigPath            string
	TemplatePath          string
	DepictionTemplatePath string
	DepictionStylePath    string
	BuildTime             time.Time
	GPGKey                string // armored private key; empty disables signing
	GPGPassphrase         string
}

// BuildTimeFromEnv resolves the build timestamp from SOURCE_DATE_EPOCH for
// reproducible builds. If the variable is unset, the current UTC time is
// returned. A non-empty but unparseable value is reported as an error.
func BuildTimeFromEnv() (time.Time, error) {
	v := os.Getenv("SOURCE_DATE_EPOCH")
	if v == "" {
		return time.Now().UTC(), nil
	}
	epoch, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid SOURCE_DATE_EPOCH %q: %w", v, err)
	}
	return time.Unix(epoch, 0).UTC(), nil
}

// Run executes the full repository build.
func Run(ctx context.Context, opts Options) error {
	cfg, err := config.Load(opts.ConfigPath)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	if err := cfg.ResolveHosting(opts.RootDir); err != nil {
		return fmt.Errorf("resolving hosting config: %w", err)
	}

	opts.GPGKey = strings.TrimSpace(opts.GPGKey)
	signed := opts.GPGKey != ""

	for _, p := range []struct {
		flag, path string
	}{
		{"--depiction-template", opts.DepictionTemplatePath},
		{"--depiction-style", opts.DepictionStylePath},
	} {
		if p.path == "" {
			continue
		}
		if _, err := os.Stat(p.path); err != nil {
			return fmt.Errorf("%s: %w", p.flag, err)
		}
	}

	if opts.DistDir == "" {
		opts.DistDir = filepath.Join(opts.RootDir, "_dist")
	}

	absOut, err := prepareOutputDir(opts.OutputDir)
	if err != nil {
		return fmt.Errorf("output dir: %w", err)
	}
	opts.OutputDir = absOut

	absDist, err := filepath.Abs(opts.DistDir)
	if err != nil {
		return fmt.Errorf("resolving dist dir: %w", err)
	}
	if absDist == absOut {
		return fmt.Errorf("dist dir and output dir must differ: both are %s", absOut)
	}
	if absDist, err = prepareOutputDir(absDist); err != nil {
		return fmt.Errorf("dist dir: %w", err)
	}
	opts.DistDir = absDist

	if opts.BuildTime.IsZero() {
		opts.BuildTime = time.Now().UTC()
	}

	allowedArch := cfg.AllowedArchitectures()
	var allEntries []*deb.PackageEntry
	for _, suite := range cfg.Suites {
		suiteEntries, err := buildSuite(ctx, opts, cfg, suite, allowedArch)
		if err != nil {
			return err
		}
		allEntries = append(allEntries, suiteEntries...)

		if err := writeLegacySuite(ctx, opts, cfg, suite); err != nil {
			return err
		}
	}

	if err := copyRootIcon(opts.RootDir, opts.OutputDir); err != nil {
		return fmt.Errorf("copying root icon: %w", err)
	}

	hasPublicKey := false
	pubKey := filepath.Join(opts.RootDir, "repo-public.key")
	if _, err := os.Stat(pubKey); err == nil {
		if err := fileutil.CopyFile(pubKey, filepath.Join(opts.OutputDir, "repo-public.key")); err != nil {
			return fmt.Errorf("copying public key: %w", err)
		}
		hasPublicKey = true
	}

	if err := depiction.Render(ctx, opts.OutputDir, allEntries, cfg, depiction.Options{
		TemplatePath: opts.DepictionTemplatePath,
		StylePath:    opts.DepictionStylePath,
	}); err != nil {
		return fmt.Errorf("rendering depictions: %w", err)
	}
	if len(allEntries) > 0 {
		if err := depiction.WriteStylesheet(opts.OutputDir, opts.DepictionStylePath); err != nil {
			return fmt.Errorf("writing depiction stylesheet: %w", err)
		}
	}

	if err := page.RenderLandingPage(ctx, opts.OutputDir, cfg, opts.TemplatePath, opts.BuildTime, signed, hasPublicKey); err != nil {
		return fmt.Errorf("rendering landing page: %w", err)
	}

	slog.Info("repository built", "output", opts.OutputDir, "signed", signed)
	return nil
}

func buildSuite(ctx context.Context, opts Options, cfg *config.RepoConfig, suite string, allowedArch map[string]bool) ([]*deb.PackageEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	suiteDir := filepath.Join(opts.DistDir, suite)
	if err := os.MkdirAll(suiteDir, 0755); err != nil {
		return nil, fmt.Errorf("creating suite dir %s: %w", suite, err)
	}

	poolSuiteDir := filepath.Join(opts.RootDir, "pool", suite, cfg.Component)
	poolInfo, statErr := os.Stat(poolSuiteDir)
	if statErr != nil && !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("checking pool dir %s: %w", poolSuiteDir, statErr)
	}

	var entries []*deb.PackageEntry
	if statErr == nil && poolInfo.IsDir() {
		scanned, err := deb.ScanPool(ctx, opts.RootDir, poolSuiteDir, allowedArch)
		if err != nil {
			return nil, fmt.Errorf("scanning pool for %s: %w", suite, err)
		}
		entries = scanned
	}

	depiction.EnrichEntries(entries, cfg)

	// APT resolves Filename by concatenating it onto the source base URI, so it
	// must stay relative to the suite this index is served from, and the payload
	// has to sit next to the index rather than in pool/. Suites are published
	// independently, so each one carries its own copy.
	for _, e := range entries {
		base := filepath.Base(e.Path)
		if err := fileutil.CopyFile(e.Path, filepath.Join(suiteDir, base)); err != nil {
			return nil, fmt.Errorf("copying %s into %s: %w", base, suite, err)
		}
		e.Filename = base
	}

	if err := repo.WritePackagesAll(ctx, entries, suiteDir); err != nil {
		return nil, fmt.Errorf("writing packages for %s: %w", suite, err)
	}

	if err := copySuiteIcon(opts.RootDir, suiteDir); err != nil {
		return nil, fmt.Errorf("copying suite icon for %s: %w", suite, err)
	}

	// Package managers show Origin or Label as the source name, so only overlays
	// are marked.
	suiteSuffix := ""
	if suite != cfg.PrimarySuite() {
		suiteSuffix = " (" + page.TitleCase(suite) + ")"
	}
	withSuffix := func(base string) string {
		if base == "" {
			return ""
		}
		return base + suiteSuffix
	}
	releaseParams := repo.ReleaseParams{
		Origin:        withSuffix(cfg.Origin),
		Label:         withSuffix(cfg.Label),
		Suite:         suite,
		Codename:      suite,
		Architectures: strings.Join(cfg.Architectures, " "),
		Components:    ".",
		Description:   withSuffix(cfg.Description),
		Date:          opts.BuildTime,
	}
	if err := repo.WriteRelease(ctx, releaseParams, suiteDir); err != nil {
		return nil, fmt.Errorf("writing release for %s: %w", suite, err)
	}

	if err := repo.SignRelease(ctx, suiteDir, opts.GPGKey, opts.GPGPassphrase); err != nil {
		return nil, fmt.Errorf("signing %s: %w", suite, err)
	}

	return entries, nil
}

// writeLegacySuite publishes a stand-in index at the Pages suite URL that the
// repository used to be served from. GitHub Pages cannot redirect, and payloads
// no longer live there, so rather than leave subscribers with an index whose
// downloads 404, the suite advertises a single stub package naming the release
// URL they should add instead.
func writeLegacySuite(ctx context.Context, opts Options, cfg *config.RepoConfig, suite string) error {
	suiteDir := filepath.Join(opts.OutputDir, suite)
	if err := os.MkdirAll(suiteDir, 0755); err != nil {
		return fmt.Errorf("creating legacy suite dir %s: %w", suite, err)
	}

	entries, err := stubEntries(ctx, opts.RootDir, cfg, suite, suiteDir)
	if err != nil {
		return fmt.Errorf("preparing stub for %s: %w", suite, err)
	}

	if err := repo.WritePackagesAll(ctx, entries, suiteDir); err != nil {
		return fmt.Errorf("writing legacy packages for %s: %w", suite, err)
	}

	if err := copySuiteIcon(opts.RootDir, suiteDir); err != nil {
		return fmt.Errorf("copying legacy suite icon for %s: %w", suite, err)
	}

	releaseParams := repo.ReleaseParams{
		Origin:        cfg.Origin,
		Label:         cfg.Label,
		Suite:         suite,
		Codename:      suite,
		Architectures: strings.Join(cfg.Architectures, " "),
		Components:    ".",
		Description:   fmt.Sprintf("%s (moved to %s)", cfg.Description, cfg.Hosting.SourceURL(suite)),
		Date:          opts.BuildTime,
	}
	if err := repo.WriteRelease(ctx, releaseParams, suiteDir); err != nil {
		return fmt.Errorf("writing legacy release for %s: %w", suite, err)
	}

	if err := repo.SignRelease(ctx, suiteDir, opts.GPGKey, opts.GPGPassphrase); err != nil {
		return fmt.Errorf("signing legacy %s: %w", suite, err)
	}

	return page.WriteSuiteIndexHTML(suiteDir, suite, cfg.Hosting.SourceURL(suite))
}

// stubEntries copies the migration stub .deb into suiteDir and returns its
// Packages entry, pointed at the suite's new source URL. It returns no entries
// when the stub is absent, which leaves the legacy suite index empty.
func stubEntries(ctx context.Context, rootDir string, cfg *config.RepoConfig, suite, suiteDir string) ([]*deb.PackageEntry, error) {
	stubDir := filepath.Join(rootDir, "resources", "source-moved")
	if _, err := os.Stat(stubDir); err != nil {
		return nil, nil
	}

	// Architecture is not filtered here: the stub is our own artifact and is
	// meant to show up regardless of what the repository accepts.
	entries, err := deb.ScanPool(ctx, stubDir, stubDir, nil)
	if err != nil {
		return nil, err
	}

	for _, e := range entries {
		base := filepath.Base(e.Path)
		if err := fileutil.CopyFile(e.Path, filepath.Join(suiteDir, base)); err != nil {
			return nil, fmt.Errorf("copying stub %s: %w", base, err)
		}
		e.Filename = base
		e.Control.Set("Description", fmt.Sprintf(
			"This source has moved. Remove it and add %s instead.", cfg.Hosting.SourceURL(suite)))
	}

	return entries, nil
}

func copySuiteIcon(rootDir, suiteDir string) error {
	iconSrc := filepath.Join(rootDir, "resources", "CydiaIcon.png")
	if _, err := os.Stat(iconSrc); err != nil {
		return nil // no icon, not an error
	}
	return fileutil.CopyFile(iconSrc, filepath.Join(suiteDir, "CydiaIcon.png"))
}

// prepareOutputDir resolves, validates and empties a directory the build owns,
// leaving the marker that proves ownership on the next run.
func prepareOutputDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", dir, err)
	}
	if err := validateOutputDir(abs); err != nil {
		return "", err
	}

	const outputMarker = ".repotool-output"
	if err := validateExistingOutputDir(abs, outputMarker); err != nil {
		return "", err
	}

	if err := os.RemoveAll(abs); err != nil {
		return "", fmt.Errorf("cleaning %s: %w", abs, err)
	}
	if err := os.MkdirAll(abs, 0755); err != nil {
		return "", fmt.Errorf("creating %s: %w", abs, err)
	}
	if err := os.WriteFile(filepath.Join(abs, outputMarker), nil, 0644); err != nil {
		return "", fmt.Errorf("writing marker in %s: %w", abs, err)
	}

	return abs, nil
}

func copyRootIcon(rootDir, outputDir string) error {
	iconSrc := filepath.Join(rootDir, "resources", "CydiaIcon.png")
	if _, err := os.Stat(iconSrc); err != nil {
		return nil // no icon, not an error
	}
	return fileutil.CopyFile(iconSrc, filepath.Join(outputDir, "CydiaIcon.png"))
}

// validateOutputDir rejects paths that would be catastrophic to RemoveAll.
func validateOutputDir(absPath string) error {
	if absPath == "/" || absPath == filepath.Dir(absPath) {
		return fmt.Errorf("refusing to use filesystem root as output dir: %s", absPath)
	}
	blocked := []string{
		// Linux
		"/bin", "/sbin", "/usr", "/lib", "/lib64",
		"/etc", "/var", "/root", "/home",
		"/boot", "/dev", "/proc", "/sys", "/run",
		"/tmp", "/opt", "/srv", "/mnt", "/media", "/snap",
		// macOS
		"/System", "/Library", "/Applications", "/Users",
		"/Volumes", "/private", "/cores", "/Network",
	}
	if slices.Contains(blocked, absPath) {
		return fmt.Errorf("refusing to use system directory as output dir: %s", absPath)
	}
	return nil
}

func validateExistingOutputDir(absPath, marker string) error {
	info, err := os.Lstat(absPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking output path %s: %w", absPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("output path %s is a symlink; refusing to delete", absPath)
	}
	if !info.IsDir() {
		return fmt.Errorf("output path %s exists and is not a directory; refusing to delete", absPath)
	}

	markerPath := filepath.Join(absPath, marker)
	markerInfo, err := os.Lstat(markerPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("output directory %s exists but has no %s marker — refusing to delete (remove manually or add the marker)", absPath, marker)
		}
		return fmt.Errorf("checking output marker %s: %w", markerPath, err)
	}
	if markerInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("output marker %s is a symlink; refusing to delete", markerPath)
	}
	if !markerInfo.Mode().IsRegular() {
		return fmt.Errorf("output marker %s is not a regular file; refusing to delete", markerPath)
	}

	return nil
}
