package uploader

import (
	"strings"
	"testing"
)

func TestSummaryTable(t *testing.T) {
	results := []RequestResult{
		{ProcessedDir: ProcessedDirectory{SourceDirPath: "data/b|x"}, StatusCode: 200, ResponseData: JolpicaUploadResponsePayload{UpdatedCount: 50, Models: map[string]JolpicaUploadResponsePerModelPayload{"Lap": {UpdatedCount: 30}, "SessionEntry": {UpdatedCount: 20}, "Race": {}}}},
		{ProcessedDir: ProcessedDirectory{SourceDirPath: "data/a"}, StatusCode: 200, ResponseData: JolpicaUploadResponsePayload{CreatedCount: 2}},
	}
	got := summaryTable(results, true)
	want := "| `data/a` | 0 updated, 2 created |\n| `data/b\\|x` | 50 updated (30 Lap, 20 SessionEntry), 0 created |\n"
	if !strings.HasPrefix(got, SummaryMarker) || !strings.Contains(got, want) {
		t.Errorf("unexpected summary:\n%s", got)
	}
}
