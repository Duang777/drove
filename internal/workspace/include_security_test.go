package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTrackedPathKeyPreservesCaseForCaseSensitiveRepository(t *testing.T) {
	got := trackedPathKey("Directory/Secret.local", false)
	if got != "Directory/Secret.local" {
		t.Fatalf("tracked path key = %q, want case preserved", got)
	}
}

func TestTrackedPathKeyFoldsCaseForCaseInsensitiveRepository(t *testing.T) {
	got := trackedPathKey("Directory/Secret.local", true)
	if got != "directory/secret.local" {
		t.Fatalf("tracked path key = %q, want folded case", got)
	}
}

func TestValidateIncludedPathRejectsInvalidUTF8(t *testing.T) {
	path := string([]byte{'i', 'n', 'v', 'a', 'l', 'i', 'd', '-', 0xff})
	if _, err := validateIncludedPath(path); err == nil {
		t.Fatal("included path validation accepted invalid UTF-8")
	}
}

func TestCopyIncludedPathUsesOpenedSourceRoot(t *testing.T) {
	sourcePath := filepath.Join(t.TempDir(), "source")
	if err := os.Mkdir(sourcePath, 0o700); err != nil {
		t.Fatalf("create source: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(sourcePath, "secret"),
		[]byte("original\n"),
		0o600,
	); err != nil {
		t.Fatalf("write source: %v", err)
	}
	destinationPath := filepath.Join(t.TempDir(), "destination")
	if err := os.Mkdir(destinationPath, 0o700); err != nil {
		t.Fatalf("create destination: %v", err)
	}
	source, err := openRealPathRoot(sourcePath)
	if err != nil {
		t.Fatalf("open source root: %v", err)
	}
	defer source.Close()
	destinationBucket, err := openRealPathRoot(filepath.Dir(destinationPath))
	if err != nil {
		t.Fatalf("open destination bucket: %v", err)
	}
	defer destinationBucket.Close()
	destination, err := openRealRootFromRoot(
		destinationBucket,
		filepath.Base(destinationPath),
	)
	if err != nil {
		t.Fatalf("open destination root: %v", err)
	}
	defer destination.Close()

	openedSourcePath := sourcePath + "-opened"
	renameErr := os.Rename(sourcePath, openedSourcePath)
	if renameErr != nil && runtime.GOOS != "windows" {
		t.Fatalf("move opened source: %v", renameErr)
	}
	if renameErr == nil {
		if err := os.Mkdir(sourcePath, 0o700); err != nil {
			t.Fatalf("replace source directory: %v", err)
		}
		if err := os.WriteFile(
			filepath.Join(sourcePath, "secret"),
			[]byte("replacement\n"),
			0o600,
		); err != nil {
			t.Fatalf("write replacement source: %v", err)
		}
	}

	if _, err := copyIncludedPath(
		source,
		destinationBucket,
		destination,
		filepath.Base(destinationPath),
		"secret",
		nil,
	); err != nil {
		t.Fatalf("copy included path: %v", err)
	}
	assertFileContents(
		t,
		filepath.Join(destinationPath, "secret"),
		"original\n",
	)
}

func TestCopyIncludedPathRejectsSameSizeRewriteDuringCopy(t *testing.T) {
	sourcePath := t.TempDir()
	sourceFile := filepath.Join(sourcePath, "secret")
	if err := os.WriteFile(sourceFile, []byte("before\n"), 0o600); err != nil {
		t.Fatalf("write source: %v", err)
	}
	sourceInfo, err := os.Stat(sourceFile)
	if err != nil {
		t.Fatalf("inspect source: %v", err)
	}
	destinationPath := t.TempDir()
	source, err := openRealPathRoot(sourcePath)
	if err != nil {
		t.Fatalf("open source root: %v", err)
	}
	defer source.Close()
	destinationBucket, err := openRealPathRoot(filepath.Dir(destinationPath))
	if err != nil {
		t.Fatalf("open destination bucket: %v", err)
	}
	defer destinationBucket.Close()
	destination, err := openRealRootFromRoot(
		destinationBucket,
		filepath.Base(destinationPath),
	)
	if err != nil {
		t.Fatalf("open destination root: %v", err)
	}
	defer destination.Close()

	_, err = copyIncludedPath(
		source,
		destinationBucket,
		destination,
		filepath.Base(destinationPath),
		"secret",
		func() {
			if err := os.WriteFile(
				sourceFile,
				[]byte("after!\n"),
				0o600,
			); err != nil {
				t.Fatalf("rewrite source: %v", err)
			}
			if err := os.Chtimes(
				sourceFile,
				sourceInfo.ModTime(),
				sourceInfo.ModTime(),
			); err != nil {
				t.Fatalf("restore source modification time: %v", err)
			}
		},
	)
	if err == nil ||
		!strings.Contains(
			err.Error(),
			"source changed while verifying copied contents",
		) {
		t.Fatalf("same-size source rewrite error = %v", err)
	}
	if _, err := os.Lstat(
		filepath.Join(destinationPath, "secret"),
	); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected source rewrite installed destination: %v", err)
	}
}

func TestCopyIncludedFilesUsesPinnedSourceRoot(t *testing.T) {
	sourcePath := filepath.Join(t.TempDir(), "source")
	if err := os.Mkdir(sourcePath, 0o700); err != nil {
		t.Fatalf("create source: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(sourcePath, "secret"),
		[]byte("original\n"),
		0o600,
	); err != nil {
		t.Fatalf("write source: %v", err)
	}
	source, err := openRealPathRoot(sourcePath)
	if err != nil {
		t.Fatalf("open source root: %v", err)
	}
	defer source.Close()

	repository := filepath.Join(t.TempDir(), "repository")
	manager, err := New(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	if err := manager.ensureManagedRoot(); err != nil {
		t.Fatalf("ensure managed root: %v", err)
	}
	if err := manager.ensureManagedBucket(repository); err != nil {
		t.Fatalf("ensure managed bucket: %v", err)
	}
	target := Workspace{
		AgentID:    testAgentID,
		Repository: repository,
		Path: filepath.Join(
			manager.root,
			repositoryHash(repository),
			testAgentID,
		),
		Branch:       "pinned-source",
		trackedPaths: map[string]struct{}{},
	}
	if err := os.Mkdir(target.Path, 0o700); err != nil {
		t.Fatalf("create destination: %v", err)
	}
	runGit(t, target.Path, "init")
	destination, err := openRealPathRoot(target.Path)
	if err != nil {
		t.Fatalf("open destination: %v", err)
	}
	target.directoryIdentity, err = openedDirectoryIdentity(destination)
	if closeErr := destination.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatalf("inspect destination identity: %v", err)
	}

	openedSourcePath := sourcePath + "-opened"
	renameErr := os.Rename(sourcePath, openedSourcePath)
	if renameErr != nil && runtime.GOOS != "windows" {
		t.Fatalf("move opened source: %v", renameErr)
	}
	if renameErr == nil {
		if err := os.Mkdir(sourcePath, 0o700); err != nil {
			t.Fatalf("replace source directory: %v", err)
		}
		if err := os.WriteFile(
			filepath.Join(sourcePath, "secret"),
			[]byte("replacement\n"),
			0o600,
		); err != nil {
			t.Fatalf("write replacement source: %v", err)
		}
	}

	if _, err := manager.copyIncludedFiles(
		source,
		target,
		[]string{"secret"},
	); err != nil {
		t.Fatalf("copy included files: %v", err)
	}
	assertFileContents(t, filepath.Join(target.Path, "secret"), "original\n")
	verifyErr := verifyRealPathRoot(sourcePath, source)
	if renameErr == nil && verifyErr == nil {
		t.Fatal("source replacement passed final identity verification")
	}
	if renameErr != nil && verifyErr != nil {
		t.Fatalf("locked source failed final identity verification: %v", verifyErr)
	}
}

func TestCopyIncludedFilesRejectsReplacementTargetIdentity(t *testing.T) {
	sourcePath := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(sourcePath, "secret"),
		[]byte("inside\n"),
		0o600,
	); err != nil {
		t.Fatalf("write source: %v", err)
	}
	source, err := openRealPathRoot(sourcePath)
	if err != nil {
		t.Fatalf("open source: %v", err)
	}
	defer source.Close()

	repository := filepath.Join(t.TempDir(), "repository")
	manager, err := New(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	if err := manager.ensureManagedRoot(); err != nil {
		t.Fatalf("ensure managed root: %v", err)
	}
	if err := manager.ensureManagedBucket(repository); err != nil {
		t.Fatalf("ensure managed bucket: %v", err)
	}
	target := Workspace{
		AgentID:    testAgentID,
		Repository: repository,
		Path: filepath.Join(
			manager.root,
			repositoryHash(repository),
			testAgentID,
		),
		Branch:       "replacement-target",
		trackedPaths: map[string]struct{}{},
	}
	if err := os.Mkdir(target.Path, 0o700); err != nil {
		t.Fatalf("create destination: %v", err)
	}
	destination, err := openRealPathRoot(target.Path)
	if err != nil {
		t.Fatalf("open destination: %v", err)
	}
	target.directoryIdentity, err = openedDirectoryIdentity(destination)
	if closeErr := destination.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatalf("inspect destination identity: %v", err)
	}
	if err := os.Rename(target.Path, target.Path+"-original"); err != nil {
		t.Fatalf("move destination: %v", err)
	}
	if err := os.Mkdir(target.Path, 0o700); err != nil {
		t.Fatalf("create replacement destination: %v", err)
	}

	if _, err := manager.copyIncludedFiles(
		source,
		target,
		[]string{"secret"},
	); err == nil {
		t.Fatal("copy accepted a replacement destination")
	}
	if _, err := os.Lstat(
		filepath.Join(target.Path, "secret"),
	); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("copy wrote into replacement destination: %v", err)
	}
}

func TestIncludedPathsUsesOpenedManifestContents(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a POSIX Git wrapper")
	}
	repository := newTestRepository(t)
	if err := os.WriteFile(
		filepath.Join(repository, "allowed.txt"),
		[]byte("allowed\n"),
		0o600,
	); err != nil {
		t.Fatalf("write allowed file: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(repository, "secret.txt"),
		[]byte("secret\n"),
		0o600,
	); err != nil {
		t.Fatalf("write secret file: %v", err)
	}
	manifestPath := filepath.Join(repository, worktreeIncludeFile)
	if err := os.WriteFile(
		manifestPath,
		[]byte("allowed.txt\n"),
		0o600,
	); err != nil {
		t.Fatalf("write include manifest: %v", err)
	}
	replacementRules := filepath.Join(t.TempDir(), "replacement-rules")
	if err := os.WriteFile(
		replacementRules,
		[]byte("secret.txt\n"),
		0o600,
	); err != nil {
		t.Fatalf("write replacement rules: %v", err)
	}
	source, err := openRealPathRoot(repository)
	if err != nil {
		t.Fatalf("open source root: %v", err)
	}
	manager, err := New(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		_ = source.Close()
		t.Fatalf("new manager: %v", err)
	}
	lease, err := newPreparationLease(
		context.Background(),
		manager,
		repository,
		source,
	)
	if err != nil {
		_ = source.Close()
		t.Fatalf("retain source repository: %v", err)
	}
	defer lease.Close()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("find Git: %v", err)
	}
	wrapper := filepath.Join(t.TempDir(), "git-wrapper")
	script := `#!/bin/sh
case " $* " in
  *" ls-files "*)
    rm -f "$DROVE_TEST_MANIFEST" || exit 91
    ln -s "$DROVE_TEST_REPLACEMENT_RULES" "$DROVE_TEST_MANIFEST" || exit 92
    ;;
esac
exec "$DROVE_TEST_REAL_GIT" "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatalf("write Git wrapper: %v", err)
	}
	t.Setenv("DROVE_TEST_MANIFEST", manifestPath)
	t.Setenv("DROVE_TEST_REPLACEMENT_RULES", replacementRules)
	t.Setenv("DROVE_TEST_REAL_GIT", realGit)
	manager.git = wrapper

	paths, err := manager.includedPaths(
		context.Background(),
		repository,
		source,
		lease.repository,
	)
	if err != nil {
		t.Fatalf("evaluate pinned include manifest: %v", err)
	}
	if len(paths) != 1 || paths[0] != "allowed.txt" {
		t.Fatalf("included paths = %q, want [allowed.txt]", paths)
	}
}

func TestCopyIncludedPathRejectsSymlinkedParent(t *testing.T) {
	sourcePath := t.TempDir()
	outsideSource := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(outsideSource, "secret"),
		[]byte("outside\n"),
		0o600,
	); err != nil {
		t.Fatalf("write outside source: %v", err)
	}
	if err := os.Symlink(
		outsideSource,
		filepath.Join(sourcePath, "linked"),
	); err != nil {
		t.Skipf("create source symlink: %v", err)
	}
	destinationPath := t.TempDir()
	source, err := openRealPathRoot(sourcePath)
	if err != nil {
		t.Fatalf("open source root: %v", err)
	}
	defer source.Close()
	destinationBucket, err := openRealPathRoot(filepath.Dir(destinationPath))
	if err != nil {
		t.Fatalf("open destination bucket: %v", err)
	}
	defer destinationBucket.Close()
	destination, err := openRealRootFromRoot(
		destinationBucket,
		filepath.Base(destinationPath),
	)
	if err != nil {
		t.Fatalf("open destination root: %v", err)
	}
	defer destination.Close()

	_, err = copyIncludedPath(
		source,
		destinationBucket,
		destination,
		filepath.Base(destinationPath),
		"linked/secret",
		nil,
	)
	if err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("copy through source symlink error = %v", err)
	}
	if _, err := os.Lstat(
		filepath.Join(destinationPath, "linked", "secret"),
	); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("copy through source symlink created destination: %v", err)
	}
}

func TestCopyIncludedPathRejectsSymlinkedDestinationParent(t *testing.T) {
	sourcePath := t.TempDir()
	if err := os.Mkdir(filepath.Join(sourcePath, "nested"), 0o700); err != nil {
		t.Fatalf("create source parent: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(sourcePath, "nested", "secret"),
		[]byte("inside\n"),
		0o600,
	); err != nil {
		t.Fatalf("write source: %v", err)
	}
	destinationPath := t.TempDir()
	outsideDestination := t.TempDir()
	if err := os.Symlink(
		outsideDestination,
		filepath.Join(destinationPath, "nested"),
	); err != nil {
		t.Skipf("create destination symlink: %v", err)
	}
	source, err := openRealPathRoot(sourcePath)
	if err != nil {
		t.Fatalf("open source root: %v", err)
	}
	defer source.Close()
	destinationBucket, err := openRealPathRoot(filepath.Dir(destinationPath))
	if err != nil {
		t.Fatalf("open destination bucket: %v", err)
	}
	defer destinationBucket.Close()
	destination, err := openRealRootFromRoot(
		destinationBucket,
		filepath.Base(destinationPath),
	)
	if err != nil {
		t.Fatalf("open destination root: %v", err)
	}
	defer destination.Close()

	if _, err := copyIncludedPath(
		source,
		destinationBucket,
		destination,
		filepath.Base(destinationPath),
		"nested/secret",
		nil,
	); err == nil {
		t.Fatal("copy accepted a symlinked destination parent")
	}
	if _, err := os.Lstat(
		filepath.Join(outsideDestination, "secret"),
	); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("copy escaped destination root or inspect failed: %v", err)
	}
}

func TestCopyIncludedPathDoesNotFollowMovedDestinationRoot(t *testing.T) {
	sourcePath := t.TempDir()
	if err := os.Mkdir(filepath.Join(sourcePath, "nested"), 0o700); err != nil {
		t.Fatalf("create source parent: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(sourcePath, "nested", "secret"),
		[]byte("inside\n"),
		0o600,
	); err != nil {
		t.Fatalf("write source: %v", err)
	}
	bucketPath := t.TempDir()
	destinationName := "workspace"
	destinationPath := filepath.Join(bucketPath, destinationName)
	if err := os.Mkdir(destinationPath, 0o700); err != nil {
		t.Fatalf("create destination: %v", err)
	}
	source, err := openRealPathRoot(sourcePath)
	if err != nil {
		t.Fatalf("open source root: %v", err)
	}
	defer source.Close()
	destinationBucket, err := openRealPathRoot(bucketPath)
	if err != nil {
		t.Fatalf("open destination bucket: %v", err)
	}
	defer destinationBucket.Close()
	destination, err := openRealRootFromRoot(
		destinationBucket,
		destinationName,
	)
	if err != nil {
		t.Fatalf("open destination root: %v", err)
	}
	defer destination.Close()

	outsidePath := filepath.Join(t.TempDir(), "moved-workspace")
	if err := os.Rename(destinationPath, outsidePath); err != nil {
		t.Fatalf("move destination outside bucket: %v", err)
	}
	_, err = copyIncludedPath(
		source,
		destinationBucket,
		destination,
		destinationName,
		"nested/secret",
		nil,
	)
	if err == nil {
		t.Fatal("copy accepted a moved destination workspace")
	}
	if _, err := os.Lstat(
		filepath.Join(destinationPath, "nested"),
	); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("copy created a replacement destination parent: %v", err)
	}
	if _, err := os.Lstat(
		filepath.Join(outsidePath, "nested", "secret"),
	); !errors.Is(
		err,
		os.ErrNotExist,
	) {
		t.Fatalf("copy wrote into moved destination: %v", err)
	}
}

func TestPrepareCopiesIncludedLiteralPathspecName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows filenames cannot contain a colon")
	}
	repository := newTestRepository(t)
	if err := os.WriteFile(
		filepath.Join(repository, "other.txt"),
		[]byte("other\n"),
		0o600,
	); err != nil {
		t.Fatalf("write other tracked file: %v", err)
	}
	runGit(t, repository, "add", "other.txt")
	runGit(t, repository, "commit", "-m", "add other tracked file")

	const includedPath = ":(exclude)tracked.txt"
	if err := os.WriteFile(
		filepath.Join(repository, includedPath),
		[]byte("local\n"),
		0o600,
	); err != nil {
		t.Fatalf("write include candidate: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(repository, worktreeIncludeFile),
		[]byte(includedPath+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write include manifest: %v", err)
	}

	manager, err := New(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	prepared, err := manager.Prepare(
		context.Background(),
		repository,
		"",
		testAgentID,
	)
	if err != nil {
		t.Fatalf("prepare workspace: %v", err)
	}
	t.Cleanup(func() {
		_ = manager.Discard(context.Background(), prepared)
	})
	if _, err := os.Stat(filepath.Join(prepared.Path, includedPath)); err != nil {
		t.Fatalf("included literal path was not copied: %v", err)
	}
}

func TestPrepareReadsTargetTrackedPathsOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test requires a POSIX shell")
	}
	repository := newTestRepository(t)
	if err := os.WriteFile(
		filepath.Join(repository, ".gitignore"),
		[]byte("*.local\n"),
		0o600,
	); err != nil {
		t.Fatalf("write gitignore: %v", err)
	}
	runGit(t, repository, "add", ".gitignore")
	runGit(t, repository, "commit", "-m", "ignore local files")
	if err := os.WriteFile(
		filepath.Join(repository, worktreeIncludeFile),
		[]byte("*.local\n"),
		0o600,
	); err != nil {
		t.Fatalf("write include manifest: %v", err)
	}
	for _, name := range []string{"first.local", "second.local", "third.local"} {
		if err := os.WriteFile(
			filepath.Join(repository, name),
			[]byte(name+"\n"),
			0o600,
		); err != nil {
			t.Fatalf("write include candidate %q: %v", name, err)
		}
	}

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("find Git: %v", err)
	}
	countPath := filepath.Join(t.TempDir(), "tracked-count")
	wrapper := filepath.Join(t.TempDir(), "git-wrapper")
	script := `#!/bin/sh
saw_ls=
saw_cached=
for argument in "$@"; do
  [ "$argument" = "ls-files" ] && saw_ls=1
  [ "$argument" = "--cached" ] && saw_cached=1
  [ "$argument" = "--error-unmatch" ] && exit 97
done
if [ -n "$saw_ls" ] && [ -n "$saw_cached" ]; then
  printf 'x\n' >> "$DROVE_TEST_COUNT"
fi
exec "$DROVE_TEST_REAL_GIT" "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatalf("write Git wrapper: %v", err)
	}
	t.Setenv("DROVE_TEST_COUNT", countPath)
	t.Setenv("DROVE_TEST_REAL_GIT", realGit)

	manager, err := New(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	manager.git = wrapper
	prepared, err := manager.Prepare(
		context.Background(),
		repository,
		"",
		testAgentID,
	)
	if err != nil {
		t.Fatalf("prepare workspace: %v", err)
	}
	t.Cleanup(func() {
		_ = manager.Discard(context.Background(), prepared)
	})
	count, err := os.ReadFile(countPath)
	if err != nil {
		t.Fatalf("read tracked-path query count: %v", err)
	}
	if string(count) != "x\n" {
		t.Fatalf("target tracked-path queries = %q, want one", count)
	}
	for _, name := range []string{"first.local", "second.local", "third.local"} {
		assertFileContents(
			t,
			filepath.Join(prepared.Path, name),
			name+"\n",
		)
	}
}

func TestPrepareSnapshotsTrackedPathsFromPrivateGitDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test requires a POSIX shell")
	}
	parent := t.TempDir()
	repository := newTestRepository(t)
	if err := os.WriteFile(
		filepath.Join(repository, ".gitignore"),
		[]byte("*.local\n"),
		0o600,
	); err != nil {
		t.Fatalf("write gitignore: %v", err)
	}
	runGit(t, repository, "add", ".gitignore")
	runGit(t, repository, "commit", "-m", "ignore local files")

	replacement := filepath.Join(parent, "replacement")
	runGit(t, repository, "branch", "tracked-replacement", "HEAD")
	runGit(
		t,
		repository,
		"worktree",
		"add",
		"--quiet",
		replacement,
		"tracked-replacement",
	)
	const includedPath = "secret.local"
	if err := os.WriteFile(
		filepath.Join(replacement, includedPath),
		[]byte("tracked replacement\n"),
		0o600,
	); err != nil {
		t.Fatalf("write replacement tracked file: %v", err)
	}
	runGit(t, replacement, "add", "-f", includedPath)
	runGit(t, replacement, "commit", "-m", "track replacement local file")

	if err := os.WriteFile(
		filepath.Join(repository, worktreeIncludeFile),
		[]byte(includedPath+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write include manifest: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(repository, includedPath),
		[]byte("source local\n"),
		0o600,
	); err != nil {
		t.Fatalf("write source included file: %v", err)
	}

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("find Git: %v", err)
	}
	marker := filepath.Join(parent, "tracked-path-swap-ran")
	wrapper := filepath.Join(parent, "git-wrapper")
	script := `#!/bin/sh
saw_ls=
saw_cached=
saw_full_name=
for argument in "$@"; do
  [ "$argument" = "ls-files" ] && saw_ls=1
  [ "$argument" = "--cached" ] && saw_cached=1
  [ "$argument" = "--full-name" ] && saw_full_name=1
done
if [ -n "$saw_ls" ] && [ -n "$saw_cached" ] &&
   [ -n "$saw_full_name" ]; then
  worktree=$GIT_WORK_TREE
  if [ -z "$worktree" ]; then
    if [ -d /proc/self/fd/3 ]; then
      worktree=$(readlink /proc/self/fd/3) || exit 90
    else
      worktree=$(pwd -P) || exit 91
    fi
  fi
  pointer="$worktree/.git"
  opened="$worktree/.git.drove-test-original"
  mv "$pointer" "$opened" || exit 92
  cp "$DROVE_TEST_REPLACEMENT_POINTER" "$pointer" || exit 93
  "$DROVE_TEST_REAL_GIT" "$@"
  status=$?
  rm -f "$pointer" || exit 94
  mv "$opened" "$pointer" || exit 95
  : > "$DROVE_TEST_MARKER"
  exit "$status"
fi
exec "$DROVE_TEST_REAL_GIT" "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatalf("write Git wrapper: %v", err)
	}
	t.Setenv(
		"DROVE_TEST_REPLACEMENT_POINTER",
		filepath.Join(replacement, ".git"),
	)
	t.Setenv("DROVE_TEST_REAL_GIT", realGit)
	t.Setenv("DROVE_TEST_MARKER", marker)

	manager, err := New(filepath.Join(parent, "data"))
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	manager.git = wrapper
	prepared, err := manager.Prepare(
		context.Background(),
		repository,
		"",
		testAgentID,
	)
	if err != nil {
		t.Fatalf("prepare workspace: %v", err)
	}
	t.Cleanup(func() {
		_ = manager.Discard(context.Background(), prepared)
	})
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("tracked-path pointer swap did not run: %v", err)
	}
	assertFileContents(
		t,
		filepath.Join(prepared.Path, includedPath),
		"source local\n",
	)
}
