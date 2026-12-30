package train

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ErrOutside is a hand-off piperun can't take a proposal's files from.
var ErrOutside = errors.New("train")

// ProposalLabel is the label every proposed candidate carries, which the candidate pipeline's trigger
// asks for.
const ProposalLabel = "pipelinegen-train"

// maxTitle is the longest title piperun takes.
const maxTitle = 200

func proposalTitle(s string) string {
	if len(s) <= maxTitle {
		return s
	}

	return strings.TrimRight(s[:strings.LastIndex(s[:maxTitle-4], " ")+1], " ") + " ..."
}

// workPath is dir relative to the step's working directory, where piperun looks for a proposal's files.
func workPath(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		return filepath.ToSlash(filepath.Clean(dir)), nil
	}

	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("train: %w", err)
	}

	rel, err := filepath.Rel(wd, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("%w: --out %s lies outside the step's working directory %s, where piperun takes a proposal's files from", ErrOutside, dir, wd)
	}

	return filepath.ToSlash(rel), nil
}

// Proposal is one candidate proposed to piperun: its ref on the repository's own remote at commit, the
// branch it lands on, and Files, its hand-off's directory relative to the step's working directory,
// which piperun attaches to the candidate's build.
type Proposal struct {
	ID     string   `json:"id"`
	Ref    string   `json:"ref"`
	Commit string   `json:"commit"`
	Base   string   `json:"base"`
	Title  string   `json:"title"`
	Labels []string `json:"labels"`
	Files  string   `json:"files"`
}

type proposals struct {
	Proposals []Proposal `json:"proposals"`
}

// propose adds p to the proposals in file, in place of an earlier one of the same id.
func propose(file string, p Proposal) error {
	var all proposals

	data, err := os.ReadFile(file) //nolint:gosec // the step's own output
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &all); err != nil {
			return fmt.Errorf("train: %s: %w", file, err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("train: %w", err)
	}

	all.Proposals = slices.DeleteFunc(all.Proposals, func(q Proposal) bool { return q.ID == p.ID })
	all.Proposals = append(all.Proposals, p)

	data, err = json.MarshalIndent(all, "", "  ")
	if err != nil {
		return fmt.Errorf("train: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		return fmt.Errorf("train: %w", err)
	}

	if err := os.WriteFile(file, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("train: %w", err)
	}

	return nil
}
