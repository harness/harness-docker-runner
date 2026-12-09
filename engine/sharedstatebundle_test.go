package engine

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	drunner "github.com/drone/runner-go/pipeline/runtime"
	"github.com/harness/harness-docker-runner/engine/spec"
	rerrors "github.com/harness/harness-docker-runner/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The golden bundles are copied from the frozen contract (docs/workspace-state-sharing/contracts/fixtures).
var bundleFixtures = []string{
	"bundle-basic",
	"bundle-empty",
	"bundle-sensitive",
	"bundle-sensitive-pruned",
	"bundle-unavailable",
}

type bundleFixture struct {
	data   string
	digest string
}

func loadBundleFixture(t *testing.T, name string) bundleFixture {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "shared-state-bundle", name+".json"))
	require.NoError(t, err)
	digest, err := os.ReadFile(filepath.Join("testdata", "shared-state-bundle", name+".sha256"))
	require.NoError(t, err)
	fixture := bundleFixture{data: string(data), digest: strings.TrimSpace(string(digest))}
	require.Equal(t, fixture.digest, sharedStateBundleDigest(fixture.data), "fixture %s is out of date", name)
	return fixture
}

func bundleStep(id string, workspace string, fixture bundleFixture, other ...*spec.File) *spec.Step {
	files := append([]*spec.File{{
		Path: "/harness/.iacm/" + SharedStateBundleFileName,
		Mode: 0400,
		Data: fixture.data,
	}}, other...)
	return &spec.Step{
		ID:         id,
		WorkingDir: workspace,
		Files:      files,
		Envs: map[string]string{
			SharedStateBundlePathEnv:   "/harness/.iacm/" + SharedStateBundleFileName,
			SharedStateBundleSHA256Env: fixture.digest,
		},
	}
}

func identityPath(p string) string { return p }

func TestValidateSharedStateBundle(t *testing.T) {
	basic := loadBundleFixture(t, "bundle-basic")
	file := func(mutate func(*spec.File)) []*spec.File {
		f := &spec.File{Path: "/harness/" + SharedStateBundleFileName, Mode: 0400, Data: basic.data}
		if mutate != nil {
			mutate(f)
		}
		return []*spec.File{f}
	}
	envs := map[string]string{SharedStateBundleSHA256Env: basic.digest}

	tests := []struct {
		name    string
		goos    string
		files   []*spec.File
		envs    map[string]string
		wantErr string
	}{
		{name: "no files", goos: "linux"},
		{name: "unrelated files are ignored", goos: "windows", files: []*spec.File{{Path: "/root/.netrc", Mode: 0600, Data: "x"}}},
		{name: "valid bundle on linux", goos: "linux", files: file(nil), envs: envs},
		{name: "valid bundle on darwin", goos: "darwin", files: file(nil), envs: envs},
		{
			name:  "uppercase digest is accepted",
			goos:  "linux",
			files: file(nil),
			envs:  map[string]string{SharedStateBundleSHA256Env: strings.ToUpper(basic.digest)},
		},
		{name: "windows cannot enforce the mode", goos: "windows", files: file(nil), envs: envs, wantErr: "cannot enforce file mode 0400"},
		{
			name:    "two bundle files",
			goos:    "linux",
			files:   append(file(nil), file(func(f *spec.File) { f.Path = "/other/" + SharedStateBundleFileName })...),
			envs:    envs,
			wantErr: "2 bundle files",
		},
		{name: "mode is not 0400", goos: "linux", files: file(func(f *spec.File) { f.Mode = 0600 }), envs: envs, wantErr: "file mode is 0600"},
		{name: "mode is unset", goos: "linux", files: file(func(f *spec.File) { f.Mode = 0 }), envs: envs, wantErr: "file mode is 0000"},
		{name: "empty file", goos: "linux", files: file(func(f *spec.File) { f.Data = "" }), envs: envs, wantErr: "file is empty"},
		{name: "digest env missing", goos: "linux", files: file(nil), envs: nil, wantErr: SharedStateBundleSHA256Env + " is not set"},
		{
			name:    "digest does not match the bytes",
			goos:    "linux",
			files:   file(func(f *spec.File) { f.Data = basic.data + " " }),
			envs:    envs,
			wantErr: "sha256 of the delivered bytes",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateSharedStateBundle(tt.goos, tt.files, tt.envs)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.IsType(t, &rerrors.BadRequestError{}, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.NotContains(t, err.Error(), basic.data, "the error must never carry bundle bytes")
		})
	}
}

func TestIsSharedStateBundleFile(t *testing.T) {
	tests := []struct {
		name string
		file *spec.File
		want bool
	}{
		{name: "nil", file: nil},
		{name: "bundle under harness", file: &spec.File{Path: "/harness/.iacm/shared-state-bundle.json"}, want: true},
		{name: "bundle at the root", file: &spec.File{Path: "shared-state-bundle.json"}, want: true},
		{name: "windows separators", file: &spec.File{Path: `C:\harness\shared-state-bundle.json`}, want: true},
		{name: "directory of that name", file: &spec.File{Path: "/harness/shared-state-bundle.json", IsDir: true}},
		{name: "different name", file: &spec.File{Path: "/harness/other.json"}},
		{name: "name is only a suffix", file: &spec.File{Path: "/harness/my-shared-state-bundle.json"}},
		{name: "empty path", file: &spec.File{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsSharedStateBundleFile(tt.file))
		})
	}
}

func TestMaterializeSharedStateBundle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not enforced on windows")
	}
	for _, name := range bundleFixtures {
		t.Run(name, func(t *testing.T) {
			fixture := loadBundleFixture(t, name)
			workspace := t.TempDir()
			keep := &spec.File{Path: filepath.Join(workspace, "other.txt"), Mode: 0600, Data: "keep"}
			step := bundleStep("step-1", workspace, fixture, keep)

			cleanup, err := materializeSharedStateBundle("linux", workspace, step, identityPath, nil)
			require.NoError(t, err)

			path := step.Envs[SharedStateBundlePathEnv]
			assert.Equal(t, SharedStateBundleFileName, filepath.Base(path))
			assert.True(t, strings.HasPrefix(path, filepath.Join(workspace, ".iacm", "shared-state")+string(filepath.Separator)),
				"path %s is not below the workspace", path)

			// exact bytes, mode and digest
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, fixture.data, string(got))
			assert.Equal(t, fixture.digest, sharedStateBundleDigest(string(got)))
			assert.Equal(t, fixture.digest, step.Envs[SharedStateBundleSHA256Env], "the digest env is left to the manager")
			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.True(t, info.Mode().IsRegular())
			assert.Equal(t, os.FileMode(0400), info.Mode().Perm())
			dirInfo, err := os.Stat(filepath.Dir(path))
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0700), dirInfo.Mode().Perm())

			// the generic file writer must not see the bundle, other files stay
			assert.Equal(t, []*spec.File{keep}, step.Files)

			cleanup()
			_, err = os.Stat(filepath.Dir(path))
			assert.True(t, os.IsNotExist(err), "unique directory should be gone, got %v", err)
			cleanup() // idempotent
		})
	}
}

func TestMaterializeSharedStateBundleStepPathConversion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not enforced on windows")
	}
	fixture := loadBundleFixture(t, "bundle-basic")
	workspace := t.TempDir()
	step := bundleStep("step-1", workspace, fixture)

	cleanup, err := materializeSharedStateBundle("linux", workspace, step, func(p string) string { return "container:" + p }, nil)
	require.NoError(t, err)
	defer cleanup()

	path := step.Envs[SharedStateBundlePathEnv]
	require.True(t, strings.HasPrefix(path, "container:"+workspace), path)
	_, err = os.Stat(strings.TrimPrefix(path, "container:"))
	assert.NoError(t, err, "the file is written at the host path; only the env var is converted")
}

func TestMaterializeSharedStateBundleWithoutBundle(t *testing.T) {
	workspace := t.TempDir()
	other := &spec.File{Path: filepath.Join(workspace, "a.txt"), Mode: 0600, Data: "a"}
	step := &spec.Step{ID: "s", WorkingDir: workspace, Files: []*spec.File{other}, Envs: map[string]string{"A": "b"}}

	cleanup, err := materializeSharedStateBundle("linux", workspace, step, identityPath, nil)
	require.NoError(t, err)
	cleanup()

	assert.Equal(t, []*spec.File{other}, step.Files)
	assert.Equal(t, map[string]string{"A": "b"}, step.Envs)
	entries, err := os.ReadDir(workspace)
	require.NoError(t, err)
	assert.Empty(t, entries, "a step without a bundle must not create anything")
}

func TestMaterializeSharedStateBundleRejects(t *testing.T) {
	fixture := loadBundleFixture(t, "bundle-basic")
	tests := []struct {
		name      string
		goos      string
		workspace func(t *testing.T) string
		mutate    func(*spec.Step)
		wantErr   string
	}{
		{name: "unsupported platform", goos: "windows", workspace: func(t *testing.T) string { return t.TempDir() }, wantErr: "cannot enforce file mode"},
		{name: "no workspace", goos: "linux", workspace: func(*testing.T) string { return "" }, wantErr: "no workspace directory"},
		{
			name:      "digest mismatch",
			goos:      "linux",
			workspace: func(t *testing.T) string { return t.TempDir() },
			mutate:    func(s *spec.Step) { s.Envs[SharedStateBundleSHA256Env] = strings.Repeat("0", 64) },
			wantErr:   "sha256 of the delivered bytes",
		},
		{
			name: "workspace is not a directory",
			goos: "linux",
			workspace: func(t *testing.T) string {
				p := filepath.Join(t.TempDir(), "file")
				require.NoError(t, os.WriteFile(p, []byte("x"), 0600))
				return p
			},
			wantErr: "failed to create the shared state bundle directory",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace := tt.workspace(t)
			step := bundleStep("step-1", workspace, fixture)
			if tt.mutate != nil {
				tt.mutate(step)
			}
			filesBefore := append([]*spec.File(nil), step.Files...)

			cleanup, err := materializeSharedStateBundle(tt.goos, workspace, step, identityPath, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.NotContains(t, err.Error(), fixture.data)
			require.NotNil(t, cleanup)
			cleanup()
			assert.Equal(t, filesBefore, step.Files, "a rejected step is left untouched")
		})
	}
}

func TestMaterializeSharedStateBundleIsUniquePerStep(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not enforced on windows")
	}
	first := loadBundleFixture(t, "bundle-basic")
	second := loadBundleFixture(t, "bundle-unavailable")
	workspace := t.TempDir()

	// same step ID twice is a retry; a different workspace content is a later stage's step
	retryA := bundleStep("same-id", workspace, first)
	retryB := bundleStep("same-id", workspace, second)
	cleanupA, err := materializeSharedStateBundle("linux", workspace, retryA, identityPath, nil)
	require.NoError(t, err)
	cleanupB, err := materializeSharedStateBundle("linux", workspace, retryB, identityPath, nil)
	require.NoError(t, err)

	pathA, pathB := retryA.Envs[SharedStateBundlePathEnv], retryB.Envs[SharedStateBundlePathEnv]
	require.NotEqual(t, pathA, pathB)
	assert.NotEqual(t, filepath.Dir(pathA), filepath.Dir(pathB))

	dataA, err := os.ReadFile(pathA)
	require.NoError(t, err)
	dataB, err := os.ReadFile(pathB)
	require.NoError(t, err)
	assert.Equal(t, first.data, string(dataA))
	assert.Equal(t, second.data, string(dataB))

	// finishing the first step leaves the concurrent one alone
	cleanupA()
	_, err = os.Stat(pathA)
	assert.True(t, os.IsNotExist(err))
	dataB, err = os.ReadFile(pathB)
	require.NoError(t, err)
	assert.Equal(t, second.data, string(dataB))

	cleanupB()
	_, err = os.Stat(pathB)
	assert.True(t, os.IsNotExist(err))

	// a later step without a bundle sees no file and no path variable
	plain := &spec.Step{ID: "later", WorkingDir: workspace, Envs: map[string]string{}}
	cleanupPlain, err := materializeSharedStateBundle("linux", workspace, plain, identityPath, nil)
	require.NoError(t, err)
	cleanupPlain()
	assert.NotContains(t, plain.Envs, SharedStateBundlePathEnv)
	assertNoBundleFiles(t, workspace)
}

func assertNoBundleFiles(t *testing.T, root string) {
	t.Helper()
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && info.Name() == SharedStateBundleFileName {
			t.Errorf("leftover bundle file %s", p)
		}
		return nil
	})
}

// seenByContainer is what a step observes of the bundle file while it runs.
type seenByContainer struct {
	path   string
	data   string
	mode   os.FileMode
	envSHA string
	files  []*spec.File
}

func TestEngineRunSharedStateBundleLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not enforced on windows")
	}
	fixture := loadBundleFixture(t, "bundle-sensitive")

	tests := []struct {
		name    string
		run     func(ctx context.Context, step *spec.Step) (*drunner.State, error)
		cancel  bool
		wantErr string
	}{
		{
			name: "success",
			run:  func(context.Context, *spec.Step) (*drunner.State, error) { return &drunner.State{Exited: true}, nil },
		},
		{
			name: "step exits non zero",
			run: func(context.Context, *spec.Step) (*drunner.State, error) {
				return &drunner.State{Exited: true, ExitCode: 1}, nil
			},
		},
		{
			name:    "runtime error",
			run:     func(context.Context, *spec.Step) (*drunner.State, error) { return nil, io.ErrUnexpectedEOF },
			wantErr: io.ErrUnexpectedEOF.Error(),
		},
		{
			name:   "canceled",
			cancel: true,
			run: func(ctx context.Context, _ *spec.Step) (*drunner.State, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
			wantErr: context.Canceled.Error(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace := t.TempDir()
			var seen seenByContainer
			e := &Engine{pipelineConfig: &spec.PipelineConfig{}}
			e.runContainer = func(ctx context.Context, _ *spec.PipelineConfig, step *spec.Step, _ io.Writer, _ *spec.OutputCapture) (*drunner.State, error) {
				path := step.Envs[SharedStateBundlePathEnv]
				data, err := os.ReadFile(path)
				require.NoError(t, err, "the file must exist before the step process starts")
				info, err := os.Stat(path)
				require.NoError(t, err)
				seen = seenByContainer{path: path, data: string(data), mode: info.Mode().Perm(), envSHA: step.Envs[SharedStateBundleSHA256Env], files: step.Files}
				return tt.run(ctx, step)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancel {
				cancel()
			}
			step := bundleStep("step-1", workspace, fixture)
			step.Image = "plugin:latest"

			state, err := e.Run(ctx, step, io.Discard, nil)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			} else {
				require.NoError(t, err)
				require.NotNil(t, state)
			}

			assert.Equal(t, fixture.data, seen.data)
			assert.Equal(t, os.FileMode(0400), seen.mode)
			assert.Equal(t, fixture.digest, seen.envSHA)
			assert.Empty(t, seen.files, "the bundle is not handed to the generic file writer")
			require.NotEmpty(t, seen.path)
			_, statErr := os.Stat(filepath.Dir(seen.path))
			assert.True(t, os.IsNotExist(statErr), "the bundle directory must be removed after the step, got %v", statErr)
			assertNoBundleFiles(t, workspace)
		})
	}
}

func TestEngineRunSharedStateBundleRetryGetsFreshFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not enforced on windows")
	}
	fixture := loadBundleFixture(t, "bundle-basic")
	workspace := t.TempDir()
	var paths []string
	e := &Engine{pipelineConfig: &spec.PipelineConfig{}}
	e.runContainer = func(_ context.Context, _ *spec.PipelineConfig, step *spec.Step, _ io.Writer, _ *spec.OutputCapture) (*drunner.State, error) {
		paths = append(paths, step.Envs[SharedStateBundlePathEnv])
		// a retry must not see what an earlier attempt left behind
		entries, err := os.ReadDir(filepath.Dir(filepath.Dir(step.Envs[SharedStateBundlePathEnv])))
		require.NoError(t, err)
		assert.Len(t, entries, 1)
		return &drunner.State{Exited: true, ExitCode: 1}, nil
	}

	for i := 0; i < 3; i++ {
		step := bundleStep("same-step", workspace, fixture)
		step.Image = "plugin:latest"
		_, err := e.Run(context.Background(), step, io.Discard, nil)
		require.NoError(t, err)
	}
	require.Len(t, paths, 3)
	assert.Len(t, map[string]bool{paths[0]: true, paths[1]: true, paths[2]: true}, 3, "every attempt gets its own path")
	assertNoBundleFiles(t, workspace)
}

func TestEngineRunSharedStateBundleRejectedBeforeStart(t *testing.T) {
	fixture := loadBundleFixture(t, "bundle-basic")
	tests := []struct {
		name    string
		mutate  func(*spec.Step)
		wantErr string
	}{
		{name: "wrong mode", mutate: func(s *spec.Step) { s.Files[0].Mode = 0644 }, wantErr: "file mode is 0644"},
		{name: "digest mismatch", mutate: func(s *spec.Step) { s.Envs[SharedStateBundleSHA256Env] = strings.Repeat("a", 64) }, wantErr: "sha256"},
		{name: "no digest", mutate: func(s *spec.Step) { delete(s.Envs, SharedStateBundleSHA256Env) }, wantErr: "is not set"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace := t.TempDir()
			started := false
			e := &Engine{pipelineConfig: &spec.PipelineConfig{}}
			e.runContainer = func(context.Context, *spec.PipelineConfig, *spec.Step, io.Writer, *spec.OutputCapture) (*drunner.State, error) {
				started = true
				return &drunner.State{Exited: true}, nil
			}
			step := bundleStep("step-1", workspace, fixture)
			step.Image = "plugin:latest"
			tt.mutate(step)

			_, err := e.Run(context.Background(), step, io.Discard, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.False(t, started, "the step must not start")
			assertNoBundleFiles(t, workspace)
		})
	}
}
