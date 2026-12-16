package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	worktreeIncludeFile    = ".worktreeinclude"
	maxWorktreeIncludeSize = 1024 * 1024
)

var errIncludedParentNotDirectory = errors.New("not a real directory")

type includeSelection struct {
	paths    []string
	manifest []byte
	exists   bool
}

type includedFileFingerprint struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func (f includedFileFingerprint) valid() bool {
	digest, err := hex.DecodeString(f.SHA256)
	return f.Size >= 0 && len(digest) == sha256.Size && err == nil
}

func includeManifestTemporaryName() string {
	return "." + worktreeIncludeFile + "-" + uuid.NewString()
}

func includedFileTemporaryName(destinationName string) string {
	return "." + destinationName + ".include-" + uuid.NewString()
}

func removeIncludeTemporary(
	root *os.Root,
	name string,
	expected *os.File,
	nextName string,
) error {
	return removeOwnedRecordPathIfSame(
		root,
		name,
		expected,
		nextName,
		nil,
	)
}

func (m *Manager) copyIncludedSelection(
	ctx context.Context,
	sourcePath string,
	sourceRoot *os.Root,
	repository repositoryCapability,
	target Workspace,
	selection includeSelection,
) (map[string]includedFileFingerprint, error) {
	if err := m.verifyIncludeSelection(
		ctx,
		sourcePath,
		sourceRoot,
		repository,
		selection,
	); err != nil {
		return nil, err
	}
	fingerprints, err := m.copyIncludedFiles(
		sourceRoot,
		target,
		selection.paths,
	)
	if err != nil {
		return nil, err
	}
	if err := m.verifyIncludeSelection(
		ctx,
		sourcePath,
		sourceRoot,
		repository,
		selection,
	); err != nil {
		return nil, err
	}
	return fingerprints, nil
}

func (m *Manager) copyIncludedFiles(
	source *os.Root,
	target Workspace,
	paths []string,
) (_ map[string]includedFileFingerprint, result error) {
	destinationBucket, err := m.openManagedBucketRoot(target)
	if err != nil {
		return nil, fmt.Errorf(
			"workspace: open include destination bucket: %w",
			err,
		)
	}
	defer func() {
		result = errors.Join(result, destinationBucket.Close())
	}()
	destination, err := openRealRootFromRoot(
		destinationBucket,
		target.AgentID,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"workspace: open include destination root: %w",
			err,
		)
	}
	defer func() {
		result = errors.Join(result, destination.Close())
	}()
	if target.directoryIdentity == "" {
		return nil, errors.New(
			"workspace: include destination identity is unavailable",
		)
	}
	destinationIdentity, err := openedDirectoryIdentity(destination)
	if err != nil {
		return nil, fmt.Errorf(
			"workspace: inspect include destination identity: %w",
			err,
		)
	}
	if destinationIdentity != target.directoryIdentity {
		return nil, errors.New(
			"workspace: include destination identity changed",
		)
	}
	if err := verifyRootEntryUnchanged(
		destinationBucket,
		target.AgentID,
		destination,
	); err != nil {
		return nil, fmt.Errorf(
			"workspace: verify include destination: %w",
			err,
		)
	}

	if len(paths) > 0 && target.trackedPaths == nil {
		return nil, errors.New(
			"workspace: target tracked-path snapshot is unavailable",
		)
	}
	fingerprints := make(map[string]includedFileFingerprint, len(paths))
	for _, relative := range paths {
		key := trackedPathKey(relative, target.trackedIgnoreCase)
		if _, tracked := target.trackedPaths[key]; tracked {
			continue
		}
		fingerprint, err := copyIncludedPath(
			source,
			destinationBucket,
			destination,
			target.AgentID,
			relative,
			nil,
		)
		if err != nil {
			return nil, fmt.Errorf(
				"workspace: copy included path %q: %w",
				relative,
				err,
			)
		}
		fingerprints[relative] = fingerprint
	}
	destinationIdentity, err = openedDirectoryIdentity(destination)
	if err != nil {
		return nil, fmt.Errorf(
			"workspace: reinspect include destination identity: %w",
			err,
		)
	}
	if destinationIdentity != target.directoryIdentity {
		return nil, errors.New(
			"workspace: include destination identity changed while copying",
		)
	}
	if err := verifyRootEntryUnchanged(
		destinationBucket,
		target.AgentID,
		destination,
	); err != nil {
		return nil, fmt.Errorf(
			"workspace: reverify include destination: %w",
			err,
		)
	}
	return fingerprints, nil
}

func (m *Manager) worktreeTrackedPaths(
	ctx context.Context,
	path string,
	repository repositoryCapability,
) (map[string]struct{}, bool, error) {
	ignoreCase, err := repositoryIgnoreCase(ctx, path, repository)
	if err != nil {
		return nil, false, err
	}
	output, err := repository.runPrivateGitAt(
		ctx,
		path,
		"",
		"--literal-pathspecs",
		"ls-files",
		"--cached",
		"--full-name",
		"-z",
	)
	if err != nil {
		return nil, false, fmt.Errorf(
			"workspace: inspect target tracked paths: %w",
			err,
		)
	}
	tracked := make(map[string]struct{})
	for _, rawPath := range strings.Split(string(output), "\x00") {
		if rawPath != "" {
			tracked[trackedPathKey(rawPath, ignoreCase)] = struct{}{}
		}
	}
	return tracked, ignoreCase, nil
}

func repositoryIgnoreCase(
	ctx context.Context,
	path string,
	repository repositoryCapability,
) (bool, error) {
	output, err := repository.runPrivateGitAt(
		ctx,
		path,
		"",
		"config",
		"--type=bool",
		"--get",
		"core.ignoreCase",
	)
	if isExitCode(err, 1) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf(
			"workspace: inspect repository path case setting: %w",
			err,
		)
	}
	switch strings.TrimSpace(string(output)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, errors.New(
			"workspace: repository path case setting is invalid",
		)
	}
}

func trackedPathKey(path string, ignoreCase bool) string {
	key := filepath.ToSlash(filepath.Clean(filepath.FromSlash(path)))
	if ignoreCase {
		key = cases.Fold().String(key)
	}
	if runtime.GOOS == "darwin" {
		key = norm.NFD.String(key)
	}
	return key
}

func (m *Manager) includedPaths(
	ctx context.Context,
	sourcePath string,
	sourceRoot *os.Root,
	repository repositoryCapability,
) ([]string, error) {
	selection, err := m.selectIncludedPaths(
		ctx,
		sourcePath,
		sourceRoot,
		repository,
	)
	return selection.paths, err
}

func (m *Manager) selectIncludedPaths(
	ctx context.Context,
	sourcePath string,
	sourceRoot *os.Root,
	repository repositoryCapability,
) (includeSelection, error) {
	manifest, exists, err := readWorktreeInclude(sourceRoot)
	if err != nil {
		return includeSelection{}, err
	}
	if !exists {
		return includeSelection{}, nil
	}
	paths, err := m.evaluateIncludedPaths(
		ctx,
		sourcePath,
		sourceRoot,
		repository,
		manifest,
	)
	if err != nil {
		return includeSelection{}, err
	}
	return includeSelection{
		paths:    paths,
		manifest: manifest,
		exists:   true,
	}, nil
}

func (m *Manager) evaluateIncludedPaths(
	ctx context.Context,
	sourcePath string,
	sourceRoot *os.Root,
	repository repositoryCapability,
	manifest []byte,
) ([]string, error) {
	output, err := m.runIncludeManifest(
		ctx,
		sourcePath,
		sourceRoot,
		repository,
		manifest,
		"ls-files",
		"--others",
		"--ignored",
		"--full-name",
		"-z",
	)
	if err != nil {
		return nil, fmt.Errorf(
			"workspace: evaluate %s: %w",
			worktreeIncludeFile,
			err,
		)
	}
	var paths []string
	for _, rawPath := range strings.Split(string(output), "\x00") {
		if rawPath == "" {
			continue
		}
		relative, err := validateIncludedPath(rawPath)
		if err != nil {
			return nil, err
		}
		paths = append(paths, relative)
	}
	sort.Strings(paths)
	unique := paths[:0]
	for _, path := range paths {
		if len(unique) == 0 || path != unique[len(unique)-1] {
			unique = append(unique, path)
		}
	}
	return unique, nil
}

func (m *Manager) verifyIncludeSelection(
	ctx context.Context,
	sourcePath string,
	sourceRoot *os.Root,
	repository repositoryCapability,
	selection includeSelection,
) error {
	if !selection.exists {
		return nil
	}
	current, err := m.evaluateIncludedPaths(
		ctx,
		sourcePath,
		sourceRoot,
		repository,
		selection.manifest,
	)
	if err != nil {
		return err
	}
	if !slices.Equal(current, selection.paths) {
		return errors.New(
			"workspace: included paths changed while preparing worktree",
		)
	}
	return nil
}

func (m *Manager) runIncludeManifest(
	ctx context.Context,
	sourcePath string,
	sourceRoot *os.Root,
	repository repositoryCapability,
	manifest []byte,
	arguments ...string,
) (_ []byte, result error) {
	directory, err := os.MkdirTemp("", "drove-worktreeinclude-")
	if err != nil {
		return nil, fmt.Errorf("workspace: create include rule directory: %w", err)
	}
	root, err := openRealPathRoot(directory)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("workspace: open include rule directory: %w", err),
			os.Remove(directory),
		)
	}
	defer func() {
		verifyErr := verifyRealPathRoot(directory, root)
		var cleanupErr error
		if verifyErr == nil {
			cleanupErr = cleanupRecordDeletionNamespace(root)
		}
		closeErr := root.Close()
		var removeErr error
		if verifyErr == nil && cleanupErr == nil {
			removeErr = os.Remove(directory)
		}
		result = errors.Join(
			result,
			verifyErr,
			cleanupErr,
			closeErr,
			removeErr,
		)
	}()

	name := includeManifestTemporaryName()
	writer, err := root.OpenFile(
		name,
		os.O_RDWR|os.O_CREATE|os.O_EXCL,
		0o600,
	)
	if err != nil {
		return nil, fmt.Errorf("workspace: create include rule file: %w", err)
	}
	if _, err := writer.Write(manifest); err != nil {
		return nil, errors.Join(
			fmt.Errorf("workspace: write include rule file: %w", err),
			removeIncludeTemporary(
				root,
				name,
				writer,
				includeManifestTemporaryName(),
			),
			writer.Close(),
		)
	}
	if err := writer.Sync(); err != nil {
		return nil, errors.Join(
			fmt.Errorf("workspace: sync include rule file: %w", err),
			removeIncludeTemporary(
				root,
				name,
				writer,
				includeManifestTemporaryName(),
			),
			writer.Close(),
		)
	}
	reader, err := root.Open(name)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("workspace: reopen include rule file: %w", err),
			removeIncludeTemporary(
				root,
				name,
				writer,
				includeManifestTemporaryName(),
			),
			writer.Close(),
		)
	}
	writerInfo, statErr := writer.Stat()
	readerInfo, readerStatErr := reader.Stat()
	closeErr := writer.Close()
	if err := errors.Join(statErr, readerStatErr, closeErr); err != nil {
		return nil, errors.Join(
			fmt.Errorf("workspace: inspect include rule file: %w", err),
			removeIncludeTemporary(
				root,
				name,
				reader,
				includeManifestTemporaryName(),
			),
			reader.Close(),
		)
	}
	if !os.SameFile(writerInfo, readerInfo) {
		return nil, errors.Join(
			errors.New("workspace: include rule file changed while reopening"),
			removeIncludeTemporary(
				root,
				name,
				reader,
				includeManifestTemporaryName(),
			),
			reader.Close(),
		)
	}
	defer func() {
		if name != "" {
			result = errors.Join(
				result,
				removeIncludeTemporary(
					root,
					name,
					reader,
					includeManifestTemporaryName(),
				),
			)
		}
		result = errors.Join(result, reader.Close())
	}()

	if err := verifyRealPathRoot(sourcePath, sourceRoot); err != nil {
		return nil, err
	}
	manifestPath := filepath.Join(directory, name)
	runCommand := func(
		command *exec.Cmd,
		cleanup func() error,
	) (_ []byte, commandResult error) {
		defer func() {
			commandResult = errors.Join(commandResult, cleanup())
		}()
		excludePath, unlinkBeforeRun, cleanupManifest, err :=
			configureIncludeManifestCommand(
				command,
				reader,
				manifestPath,
			)
		if err != nil {
			return nil, err
		}
		defer func() {
			commandResult = errors.Join(commandResult, cleanupManifest())
		}()
		if unlinkBeforeRun && name != "" {
			if err := removeIncludeTemporary(
				root,
				name,
				reader,
				includeManifestTemporaryName(),
			); err != nil {
				return nil, fmt.Errorf(
					"workspace: unlink include rule file: %w",
					err,
				)
			}
			name = ""
		}
		command.Args = append(
			command.Args,
			"--exclude-from="+excludePath,
			"--",
			":(top)",
		)
		return runGitCommand(command, "")
	}

	command, cleanupCommand, err := repository.privateGitCommand(
		ctx,
		arguments...,
	)
	if err != nil {
		return nil, err
	}
	output, commandErr := runCommand(command, cleanupCommand)

	var sourceVerificationErr error
	if commandErr == nil && repository.gitRoot != nil {
		sourceVerificationErr = verifyRealPathRoot(
			repository.gitPath,
			repository.gitRoot,
		)
		if sourceVerificationErr == nil && repository.commonRoot != nil {
			sourceVerificationErr = verifyRealPathRoot(
				repository.commonPath,
				repository.commonRoot,
			)
		}
	}
	if commandErr == nil && sourceVerificationErr == nil &&
		repository.gitRoot != nil {
		if _, err := reader.Seek(0, io.SeekStart); err != nil {
			sourceVerificationErr = err
		} else {
			verifier, cleanupVerifier, err := repository.worktreeCommand(
				ctx,
				arguments...,
			)
			if err != nil {
				sourceVerificationErr = err
			} else {
				verifiedOutput, err := runCommand(
					verifier,
					cleanupVerifier,
				)
				sourceVerificationErr = err
				if err == nil && !bytes.Equal(output, verifiedOutput) {
					sourceVerificationErr = errors.New(
						"workspace: included paths changed while " +
							"verifying source root",
					)
				}
			}
		}
	}

	verifyErr := errors.Join(
		verifyIncludeManifest(
			root,
			name,
			reader,
			readerInfo,
			manifest,
		),
		verifyRealPathRoot(sourcePath, sourceRoot),
	)
	if err := errors.Join(commandErr, sourceVerificationErr, verifyErr); err != nil {
		return nil, err
	}
	return output, nil
}

func verifyIncludeManifest(
	root *os.Root,
	name string,
	reader *os.File,
	before os.FileInfo,
	want []byte,
) error {
	after, err := reader.Stat()
	if err != nil {
		return fmt.Errorf("workspace: reinspect include rule file: %w", err)
	}
	if !os.SameFile(before, after) ||
		after.Size() != before.Size() ||
		after.Mode() != before.Mode() ||
		!after.ModTime().Equal(before.ModTime()) {
		return errors.New("workspace: include rule file changed while Git read it")
	}
	if name != "" {
		current, err := root.Lstat(name)
		if err != nil {
			return fmt.Errorf("workspace: recheck include rule file: %w", err)
		}
		if !os.SameFile(after, current) {
			return errors.New(
				"workspace: include rule path changed while Git read it",
			)
		}
	}
	if _, err := reader.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("workspace: rewind include rule file: %w", err)
	}
	got, err := io.ReadAll(io.LimitReader(reader, maxWorktreeIncludeSize+1))
	if err != nil {
		return fmt.Errorf("workspace: reread include rule file: %w", err)
	}
	if !bytes.Equal(got, want) {
		return errors.New("workspace: include rules changed while Git read them")
	}
	return nil
}

func readWorktreeInclude(
	sourceRoot *os.Root,
) (_ []byte, _ bool, result error) {
	info, err := sourceRoot.Lstat(worktreeIncludeFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf(
			"workspace: inspect %s: %w",
			worktreeIncludeFile,
			err,
		)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, false, fmt.Errorf(
			"workspace: %s must be a regular file",
			worktreeIncludeFile,
		)
	}
	if info.Size() > maxWorktreeIncludeSize {
		return nil, false, fmt.Errorf(
			"workspace: %s exceeds %d bytes",
			worktreeIncludeFile,
			maxWorktreeIncludeSize,
		)
	}
	file, err := sourceRoot.Open(worktreeIncludeFile)
	if err != nil {
		return nil, false, fmt.Errorf(
			"workspace: open %s: %w",
			worktreeIncludeFile,
			err,
		)
	}
	defer func() {
		result = errors.Join(result, file.Close())
	}()
	opened, err := file.Stat()
	if err != nil {
		return nil, false, fmt.Errorf(
			"workspace: inspect opened %s: %w",
			worktreeIncludeFile,
			err,
		)
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, false, fmt.Errorf(
			"workspace: %s changed while opening",
			worktreeIncludeFile,
		)
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxWorktreeIncludeSize+1))
	if err != nil {
		return nil, false, fmt.Errorf(
			"workspace: read %s: %w",
			worktreeIncludeFile,
			err,
		)
	}
	if len(raw) > maxWorktreeIncludeSize {
		return nil, false, fmt.Errorf(
			"workspace: %s exceeds %d bytes",
			worktreeIncludeFile,
			maxWorktreeIncludeSize,
		)
	}
	after, err := file.Stat()
	if err != nil {
		return nil, false, fmt.Errorf(
			"workspace: reinspect %s: %w",
			worktreeIncludeFile,
			err,
		)
	}
	current, err := sourceRoot.Lstat(worktreeIncludeFile)
	if err != nil {
		return nil, false, fmt.Errorf(
			"workspace: recheck %s: %w",
			worktreeIncludeFile,
			err,
		)
	}
	if !os.SameFile(opened, after) ||
		!os.SameFile(opened, current) ||
		after.Size() != opened.Size() ||
		after.Mode() != opened.Mode() ||
		!after.ModTime().Equal(opened.ModTime()) {
		return nil, false, fmt.Errorf(
			"workspace: %s changed while reading",
			worktreeIncludeFile,
		)
	}
	return raw, true, nil
}

func validateIncludedPath(path string) (string, error) {
	if !utf8.ValidString(path) {
		return "", fmt.Errorf("workspace: invalid included path %q", path)
	}
	path = filepath.FromSlash(path)
	clean := filepath.Clean(path)
	if clean == "." ||
		filepath.IsAbs(clean) ||
		clean == ".." ||
		strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("workspace: invalid included path %q", path)
	}
	return clean, nil
}

func includedFileChanged(
	root *os.Root,
	relative string,
	expected includedFileFingerprint,
) (_ bool, result error) {
	directory, name := filepath.Dir(relative), filepath.Base(relative)
	parent, owned, err := openIncludedParent(root, directory, false)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if errors.Is(err, errIncludedParentNotDirectory) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if owned {
		defer func() { result = errors.Join(result, parent.Close()) }()
	}
	info, err := parent.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect copy: %w", err)
	}
	if expected.SHA256 == "" || !info.Mode().IsRegular() || info.Size() != expected.Size {
		return true, nil
	}
	file, err := parent.Open(name)
	if err != nil {
		return false, fmt.Errorf("open copy: %w", err)
	}
	defer func() { result = errors.Join(result, file.Close()) }()
	opened, err := file.Stat()
	if err != nil {
		return false, fmt.Errorf("inspect opened copy: %w", err)
	}
	if !os.SameFile(info, opened) || opened.Mode() != info.Mode() || opened.Size() != info.Size() {
		return true, nil
	}
	digest := sha256.New()
	size, err := io.Copy(digest, io.LimitReader(file, expected.Size))
	if err != nil {
		return false, fmt.Errorf("read copy: %w", err)
	}
	current, err := parent.Lstat(name)
	if err != nil {
		return false, fmt.Errorf("reinspect copy: %w", err)
	}
	if err := verifyRootEntryUnchanged(root, directory, parent); err != nil {
		return false, fmt.Errorf("reverify copy parent: %w", err)
	}
	return size != expected.Size ||
		!os.SameFile(opened, current) ||
		current.Size() != opened.Size() ||
		current.Mode() != opened.Mode() ||
		!current.ModTime().Equal(opened.ModTime()) ||
		hex.EncodeToString(digest.Sum(nil)) != expected.SHA256, nil
}

func copyIncludedPath(
	sourceRoot *os.Root,
	destinationBucket *os.Root,
	destinationRoot *os.Root,
	destinationName string,
	relative string,
	afterCopy func(),
) (fingerprint includedFileFingerprint, result error) {
	relative, err := validateIncludedPath(relative)
	if err != nil {
		return fingerprint, err
	}
	if filepath.Base(destinationName) != destinationName ||
		destinationName == "." {
		return fingerprint, fmt.Errorf(
			"destination workspace name %q is invalid",
			destinationName,
		)
	}
	directory := filepath.Dir(relative)
	name := filepath.Base(relative)

	sourceParent, sourceOwned, err := openIncludedParent(
		sourceRoot,
		directory,
		false,
	)
	if err != nil {
		return fingerprint, err
	}
	if sourceOwned {
		defer func() {
			result = errors.Join(result, sourceParent.Close())
		}()
	}
	sourceInfo, err := sourceParent.Lstat(name)
	if err != nil {
		return fingerprint, fmt.Errorf("inspect source: %w", err)
	}
	if !sourceInfo.Mode().IsRegular() ||
		sourceInfo.Mode()&os.ModeSymlink != 0 {
		if sourceInfo.Mode()&os.ModeSymlink != 0 {
			return fingerprint, errors.New("symbolic links are unsupported")
		}
		return fingerprint, fmt.Errorf("source mode %s is unsupported", sourceInfo.Mode())
	}
	input, err := sourceParent.Open(name)
	if err != nil {
		return fingerprint, fmt.Errorf("open source: %w", err)
	}
	defer func() {
		result = errors.Join(result, input.Close())
	}()
	openedInfo, err := input.Stat()
	if err != nil {
		return fingerprint, fmt.Errorf("inspect opened source: %w", err)
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(sourceInfo, openedInfo) {
		return fingerprint, errors.New("source changed while opening")
	}

	destinationParent, destinationOwned, err := openIncludedParent(
		destinationRoot,
		directory,
		true,
	)
	if err != nil {
		return fingerprint, fmt.Errorf("open destination parent: %w", err)
	}
	if destinationOwned {
		defer func() {
			result = errors.Join(result, destinationParent.Close())
		}()
	}
	if err := verifyRootEntryUnchanged(
		destinationBucket,
		destinationName,
		destinationRoot,
	); err != nil {
		return fingerprint, fmt.Errorf("verify destination workspace: %w", err)
	}
	if err := verifyRootEntryUnchanged(
		destinationRoot,
		directory,
		destinationParent,
	); err != nil {
		return fingerprint, fmt.Errorf("verify destination parent: %w", err)
	}

	temporaryName := includedFileTemporaryName(destinationName)
	output, err := destinationParent.OpenFile(
		temporaryName,
		os.O_WRONLY|os.O_CREATE|os.O_EXCL,
		openedInfo.Mode().Perm(),
	)
	if err != nil {
		return fingerprint, fmt.Errorf("create staged destination: %w", err)
	}
	outputOpen := true
	defer func() {
		if temporaryName != "" {
			result = errors.Join(
				result,
				removeIncludeTemporary(
					destinationParent,
					temporaryName,
					output,
					includedFileTemporaryName(destinationName),
				),
			)
		}
		if outputOpen {
			result = errors.Join(result, output.Close())
		}
	}()
	copiedDigest := sha256.New()
	copied, err := io.Copy(io.MultiWriter(output, copiedDigest), input)
	if err != nil {
		return fingerprint, fmt.Errorf("copy staged contents: %w", err)
	}
	if afterCopy != nil {
		afterCopy()
	}
	afterCopyInfo, err := input.Stat()
	if err != nil {
		return fingerprint, fmt.Errorf("reinspect copied source: %w", err)
	}
	if copied != openedInfo.Size() ||
		afterCopyInfo.Size() != openedInfo.Size() ||
		afterCopyInfo.Mode() != openedInfo.Mode() ||
		!afterCopyInfo.ModTime().Equal(openedInfo.ModTime()) {
		return fingerprint, errors.New("source changed while copying")
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		return fingerprint, fmt.Errorf("rewind copied source: %w", err)
	}
	verifiedDigest := sha256.New()
	verified, err := io.Copy(verifiedDigest, input)
	if err != nil {
		return fingerprint, fmt.Errorf("verify copied source contents: %w", err)
	}
	afterVerification, err := input.Stat()
	if err != nil {
		return fingerprint, fmt.Errorf("reinspect verified source: %w", err)
	}
	if verified != openedInfo.Size() ||
		afterVerification.Size() != openedInfo.Size() ||
		afterVerification.Mode() != openedInfo.Mode() ||
		!afterVerification.ModTime().Equal(openedInfo.ModTime()) ||
		!bytes.Equal(copiedDigest.Sum(nil), verifiedDigest.Sum(nil)) {
		return fingerprint, errors.New("source changed while verifying copied contents")
	}
	if err := output.Chmod(openedInfo.Mode().Perm()); err != nil {
		return fingerprint, fmt.Errorf("set staged destination mode: %w", err)
	}
	stagedInfo, err := output.Stat()
	if err != nil {
		return fingerprint, fmt.Errorf("inspect staged destination: %w", err)
	}
	if stagedInfo.Mode().Perm() != openedInfo.Mode().Perm() {
		return fingerprint, errors.New("staged destination mode does not match source")
	}
	if err := output.Sync(); err != nil {
		return fingerprint, fmt.Errorf("sync staged destination: %w", err)
	}

	if err := verifyRootEntryUnchanged(
		destinationBucket,
		destinationName,
		destinationRoot,
	); err != nil {
		return fingerprint, fmt.Errorf("verify destination workspace: %w", err)
	}
	if err := verifyRootEntryUnchanged(
		destinationRoot,
		directory,
		destinationParent,
	); err != nil {
		return fingerprint, fmt.Errorf("verify destination parent: %w", err)
	}

	directoryFile, err := openRecordDirectory(destinationParent)
	if err != nil {
		return fingerprint, fmt.Errorf("open destination parent for install: %w", err)
	}
	installed, renameErr := renameRecordFile(
		directoryFile,
		output,
		temporaryName,
		name,
		false,
	)
	if !installed {
		directoryCloseErr := directoryFile.Close()
		if err := errors.Join(renameErr, directoryCloseErr); err != nil {
			return fingerprint, fmt.Errorf("install destination: %w", err)
		}
		return fingerprint, errors.New("destination was not installed")
	}
	closeErr := output.Close()
	outputOpen = false
	syncErr := syncRecordDirectory(directoryFile)
	directoryCloseErr := directoryFile.Close()
	if err := errors.Join(
		renameErr,
		closeErr,
		syncErr,
		directoryCloseErr,
	); err != nil {
		return fingerprint, fmt.Errorf("sync installed destination: %w", err)
	}
	if err := verifyRootEntryUnchanged(
		destinationBucket,
		destinationName,
		destinationRoot,
	); err != nil {
		return fingerprint, fmt.Errorf("reverify destination workspace: %w", err)
	}
	if err := verifyRootEntryUnchanged(
		destinationRoot,
		directory,
		destinationParent,
	); err != nil {
		return fingerprint, fmt.Errorf("reverify destination parent: %w", err)
	}
	return includedFileFingerprint{
		Size:   copied,
		SHA256: hex.EncodeToString(copiedDigest.Sum(nil)),
	}, nil
}

func openIncludedParent(
	root *os.Root,
	directory string,
	create bool,
) (_ *os.Root, _ bool, result error) {
	current := root
	currentOwned := false
	defer func() {
		if result != nil && currentOwned {
			result = errors.Join(result, current.Close())
		}
	}()
	for _, component := range strings.Split(
		directory,
		string(filepath.Separator),
	) {
		if component == "." || component == "" {
			continue
		}
		info, err := current.Lstat(component)
		switch {
		case errors.Is(err, os.ErrNotExist) && create:
			if err := current.Mkdir(component, 0o700); err != nil &&
				!errors.Is(err, os.ErrExist) {
				return nil, false, fmt.Errorf(
					"create destination directory %q: %w",
					component,
					err,
				)
			}
			directory, openErr := openRecordDirectory(current)
			if openErr != nil {
				return nil, false, fmt.Errorf(
					"open destination parent for sync: %w",
					openErr,
				)
			}
			syncErr := syncRecordDirectory(directory)
			closeErr := directory.Close()
			if err := errors.Join(syncErr, closeErr); err != nil {
				return nil, false, fmt.Errorf(
					"sync created destination directory %q: %w",
					component,
					err,
				)
			}
			info, err = current.Lstat(component)
			if err != nil {
				return nil, false, fmt.Errorf(
					"inspect created destination directory %q: %w",
					component,
					err,
				)
			}
		case err != nil:
			return nil, false, fmt.Errorf(
				"inspect included directory %q: %w",
				component,
				err,
			)
		case !info.IsDir() || info.Mode()&os.ModeSymlink != 0:
			return nil, false, fmt.Errorf(
				"included parent %q: %w",
				component,
				errIncludedParentNotDirectory,
			)
		}
		next, err := openRealRootFromRoot(current, component)
		if err != nil {
			return nil, false, fmt.Errorf(
				"open included directory %q: %w",
				component,
				err,
			)
		}
		if currentOwned {
			if err := current.Close(); err != nil {
				_ = next.Close()
				return nil, false, fmt.Errorf(
					"close included directory %q: %w",
					component,
					err,
				)
			}
		}
		current = next
		currentOwned = true
	}
	return current, currentOwned, nil
}
