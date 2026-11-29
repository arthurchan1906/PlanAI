package hook

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"aipmc/store"
)

func emitCodexCurrentWork(projectDir, sessionID string, out io.Writer) error {
	work, runtimeDir, err := store.ReadCurrentWork(projectDir)
	if err == nil && work == nil {
		return nil
	}

	card := "当前工作记录待核对。请检查项目的 `current-work.json` 格式，或用 `aipmc start` 查看。"
	repeat := err != nil
	if work != nil {
		card = work.Briefing()
		repeat = len(work.SourceReview) != 0
	}
	version := fmt.Sprintf("%x", sha256.Sum256([]byte(card)))
	var receipt string
	if sessionID != "" && runtimeDir != "" {
		receipt = filepath.Join(runtimeDir, "cache", "work-card", fmt.Sprintf("%x", sha256.Sum256([]byte(sessionID))))
		if !repeat {
			if previous, err := os.ReadFile(receipt); err == nil && string(previous) == version {
				return nil
			}
		}
	}

	if outputErr := json.NewEncoder(out).Encode(map[string]any{
		"hookSpecificOutput": map[string]string{
			"hookEventName":     "UserPromptSubmit",
			"additionalContext": card,
		},
	}); outputErr != nil {
		return errors.Join(err, outputErr)
	}
	if receipt == "" {
		return err
	}
	if repeat {
		// Recovering the same confirmed content should also deliver a fresh card.
		if removeErr := os.Remove(receipt); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return errors.Join(err, removeErr)
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(receipt), 0755); err != nil {
		return err
	}
	return os.WriteFile(receipt, []byte(version), 0600)
}
