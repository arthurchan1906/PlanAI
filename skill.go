package main

import (
	_ "embed"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed skills/aipm-resume/SKILL.md
var resumeSkill []byte

func writeSkillFile(projectRoot string) error {
	skillDir := filepath.Join(projectRoot, ".claude", "skills", "aipm-resume")
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(skillDir, "SKILL.md"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, writeErr := file.Write(resumeSkill)
	return errors.Join(writeErr, file.Close())
}
