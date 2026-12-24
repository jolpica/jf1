package uploader

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

// SummaryMarker is the first line of a summary file, so a workflow can find and update its earlier comment.
const SummaryMarker = "<!-- jf1-dry-run-summary -->"

type summaryRow struct {
	dir    string
	result string
}

// summaryTable renders upload results as a markdown table, one row per imported directory.
func summaryTable(results []RequestResult, dryRun bool) string {
	rows := make([]summaryRow, 0, len(results))
	for _, r := range results {
		dir := r.ProcessedDir.SourceDirPath
		var result string
		switch {
		case r.Err != nil:
			result = "failed: " + r.Err.Error()
		case r.StatusCode >= 300:
			result = fmt.Sprintf("failed (%d): %d errors", r.StatusCode, len(r.ResponseData.Errors))
		default:
			result = fmt.Sprintf("%d updated%s, %d created", r.ResponseData.UpdatedCount, perModel(r.ResponseData), r.ResponseData.CreatedCount)
		}
		rows = append(rows, summaryRow{dir, result})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].dir < rows[j].dir })

	var b strings.Builder
	b.WriteString(SummaryMarker + "\n")
	if dryRun {
		b.WriteString("Dry run against production:\n\n")
	} else {
		b.WriteString("Upload results:\n\n")
	}
	if len(rows) == 0 {
		b.WriteString("No new or changed data to import.\n")
		return b.String()
	}
	b.WriteString("| Import | Result |\n|---|---|\n")
	for _, row := range rows {
		fmt.Fprintf(&b, "| `%s` | %s |\n", escapeCell(row.dir, true), escapeCell(row.result, false))
	}
	return b.String()
}

// perModel formats " (30 Lap, 20 SessionEntry)" from the models that had updates.
func perModel(resp JolpicaUploadResponsePayload) string {
	names := make([]string, 0, len(resp.Models))
	for name, m := range resp.Models {
		if m.UpdatedCount > 0 {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = fmt.Sprintf("%d %s", resp.Models[name].UpdatedCount, name)
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// escapeCell makes text safe inside a markdown table cell. Directory names come from PR contents.
func escapeCell(s string, code bool) string {
	s = strings.NewReplacer("\r", " ", "\n", " ", "|", "\\|").Replace(s)
	if code {
		s = strings.ReplaceAll(s, "`", "'")
	} else {
		s = strings.NewReplacer("<", "&lt;", ">", "&gt;", "`", "'", "@", "@​").Replace(s)
	}
	return s
}

func writeSummaryFile(path string, results []RequestResult, dryRun bool) error {
	return os.WriteFile(path, []byte(summaryTable(results, dryRun)), 0o644)
}
