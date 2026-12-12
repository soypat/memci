package main

import (
	"os"
	"path/filepath"
)

// saveArtifacts copies the files t's upload_artifacts names to its directory
// under -artifacts-dir, for the action to keep: the binaries as base-<elf>
// and head-<elf>, and bindiff's diff as bindiff.json. A file the target does
// not have -- the base build of a target new on the head, the diff of one
// there was nothing to diff against -- is left out.
func saveArtifacts(cfg config, t target, basePath, headPath string, diff []byte) error {
	if cfg.artifactsDir == "" || t.artifacts == 0 {
		return nil
	}
	dir := artifactDir(cfg, t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if t.artifacts&artifactELF != 0 {
		elf := filepath.Base(t.ELF)
		if basePath != "" {
			if err := stash(basePath, filepath.Join(dir, "base-"+elf)); err != nil {
				return err
			}
		}
		if err := stash(headPath, filepath.Join(dir, "head-"+elf)); err != nil {
			return err
		}
	}
	if t.artifacts&artifactBindiff != 0 && diff != nil {
		if err := os.WriteFile(filepath.Join(dir, "bindiff.json"), diff, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// artifactDir is where t's artifacts go.
func artifactDir(cfg config, t target) string {
	return filepath.Join(cfg.artifactsDir, fileSafe(t.Name))
}
