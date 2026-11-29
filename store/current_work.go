package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CurrentWork is the project's explicitly confirmed work for the next handoff.
type CurrentWork struct {
	Focus           string            `json:"focus"`
	Source          string            `json:"source"`
	SourcePath      string            `json:"source_path,omitempty"`
	ConfirmedAt     string            `json:"confirmed_at"`
	Next            *WorkAction       `json:"next,omitempty"`
	Waiting         []WorkWait        `json:"waiting,omitempty"`
	SourceReview    []WorkSourceIssue `json:"-"`
	verifiedSources bool
	recentEdit      *workEdit
}

type WorkAction struct {
	TaskID    string         `json:"task_id"`
	Action    string         `json:"action"`
	Reason    string         `json:"reason"`
	WriteBack string         `json:"write_back"`
	Evidence  []WorkEvidence `json:"evidence,omitempty"`
}

type WorkEvidence struct {
	Source  string `json:"source"`
	Path    string `json:"path,omitempty"`
	Use     string `json:"use"`
	Excerpt string `json:"excerpt,omitempty"`
}

type WorkWait struct {
	TaskID    string `json:"task_id"`
	Condition string `json:"condition"`
	Resume    string `json:"resume"`
}

type workEdit struct {
	path string
	FileTouch
}

// ReadCurrentWork returns nil for projects without an explicit current-work.json.
// A hook supplies its project directory so a different process cwd cannot
// accidentally select another project's work.
func ReadCurrentWork(projectDir string) (*CurrentWork, string, error) {
	location, err := workLocationFor(projectDir)
	if err != nil {
		return nil, "", err
	}
	work, err := readWorkFile(location.runtime)
	if err != nil || work == nil {
		return work, location.runtime, err
	}
	work.checkSources(location)
	if !work.verifiedSources && len(work.SourceReview) == 0 {
		work.recentEdit = work.latestEvidenceEdit(location)
	}
	return work, location.runtime, nil
}

func readWorkFile(runtimeDir string) (*CurrentWork, error) {
	f, err := os.Open(filepath.Join(runtimeDir, "current-work.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	const maxCardBytes = 16 * 1024
	data, err := io.ReadAll(io.LimitReader(f, maxCardBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCardBytes {
		return nil, fmt.Errorf("current-work.json exceeds %d bytes", maxCardBytes)
	}
	var work CurrentWork
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &work); err != nil {
		return nil, fmt.Errorf("read current-work.json: %w", err)
	}
	if strings.TrimSpace(work.Focus) == "" || strings.TrimSpace(work.Source) == "" || strings.TrimSpace(work.ConfirmedAt) == "" {
		return nil, errors.New("current-work.json requires focus, source and confirmed_at")
	}
	if work.Next != nil && (strings.TrimSpace(work.Next.TaskID) == "" || strings.TrimSpace(work.Next.Action) == "" || strings.TrimSpace(work.Next.Reason) == "" || strings.TrimSpace(work.Next.WriteBack) == "") {
		return nil, errors.New("current-work.json next requires task_id, action, reason and write_back")
	}
	for _, item := range work.Waiting {
		if strings.TrimSpace(item.TaskID) == "" || strings.TrimSpace(item.Condition) == "" || strings.TrimSpace(item.Resume) == "" {
			return nil, errors.New("current-work.json waiting requires task_id, condition and resume")
		}
		if work.Next != nil && work.Next.TaskID == item.TaskID {
			return nil, fmt.Errorf("current-work.json lists %s as both ready and waiting", item.TaskID)
		}
	}
	return &work, nil
}

func (w CurrentWork) latestEvidenceEdit(location workLocation) *workEdit {
	if w.Next == nil {
		return nil
	}
	const layout = "2006-01-02T15:04:05"
	checked, err := time.ParseInLocation(layout, w.ConfirmedAt, time.Local)
	if err != nil {
		checked, err = time.Parse(time.RFC3339, w.ConfirmedAt)
		if err != nil {
			return nil // A date alone cannot order a same-day edit against the check.
		}
	}
	since := checked.Local().Format(layout)
	projectDir := ""
	if location.runtime == filepath.Join(location.root, ".pmai") {
		projectDir = location.root
	}
	var latest *workEdit
	for _, evidence := range w.Next.Evidence {
		path := sourcePath(evidence.Path)
		if !validWorkSource(path) {
			continue
		}
		touches, err := GetRecentFileSessionsFor(projectDir, path, since, 20)
		if err != nil {
			continue
		}
		for _, touch := range touches {
			if touch.CreatedAt <= since || (touch.Op != "edit" && touch.Op != "write") {
				continue
			}
			if latest == nil || touch.CreatedAt > latest.CreatedAt {
				latest = &workEdit{path, touch}
			}
			break
		}
	}
	return latest
}

func (w CurrentWork) Briefing() string {
	var b strings.Builder
	if len(w.SourceReview) != 0 {
		b.WriteString(w.ReviewBriefing())
		b.WriteString("\n")
		return b.String()
	}
	b.WriteString("## 当前工作\n\n")
	confirmedAt := w.ConfirmedAt
	if confirmed, err := time.Parse(time.RFC3339, confirmedAt); err == nil {
		confirmedAt = confirmed.Local().Format("2006-01-02 15:04:05 MST")
	}
	fmt.Fprintf(&b, "- **当前重点** %s\n- **来源** %s（核对于 %s）\n", w.Focus, w.Source, confirmedAt)
	if !w.verifiedSources {
		b.WriteString("- **来源校验** 尚未登记来源基线。核对工作卡中的项目状态文件后运行 `aipmc brief confirm`。\n")
	}
	if w.projectSourceFile() == "" {
		b.WriteString("- **来源校验** " + missingProjectSource + "\n")
	}
	if next := w.Next; next != nil {
		fmt.Fprintf(&b, "- **现在可做** %s（%s）\n- **依据** %s\n- **写回位置** %s\n", next.Action, next.TaskID, next.Reason, next.WriteBack)
		for _, evidence := range next.Evidence {
			fmt.Fprintf(&b, "  - %s — %s\n", evidence.Source, evidence.Use)
			if evidence.Path != "" && evidence.Path != evidence.Source {
				fmt.Fprintf(&b, "    文件 %s\n", evidence.Path)
			}
			if evidence.Excerpt != "" {
				fmt.Fprintf(&b, "    摘录 %s\n", evidence.Excerpt)
			}
		}
	}
	for _, item := range w.Waiting {
		fmt.Fprintf(&b, "- **等待** %s（%s）。满足后，%s\n", item.Condition, item.TaskID, item.Resume)
	}
	if edit := w.recentEdit; edit != nil {
		fmt.Fprintf(&b, "- **待核对** 上次确认后捕获到 %s 的编辑活动（讨论 %s，会话 %s，%s）。核对它是否改变当前动作或证据。\n", edit.path, edit.ID, edit.SessionID, edit.CreatedAt)
	}
	return b.String()
}
