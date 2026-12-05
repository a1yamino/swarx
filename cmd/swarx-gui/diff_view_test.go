package main

import (
	"testing"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestUnifiedDiffKeepsBlankContextWithoutPhantomTrailingLine(t *testing.T) {
	patch := "diff --git a/file.txt b/file.txt\n" +
		"--- a/file.txt\n+++ b/file.txt\n" +
		"@@ -1,2 +1,3 @@\n unchanged\n+inserted\n \n"
	files := parseUnifiedPatchByFile(protocol.BranchDiff{Patch: patch})
	if len(files) != 1 {
		t.Fatalf("expected one parsed file, got %+v", files)
	}
	file := files[0]
	if file.LineCount != 7 || len(file.Lines) != 4 {
		t.Fatalf("expected seven patch lines and four rendered lines, got %+v", file)
	}
	last := file.Lines[3]
	if last.Kind != diffLineContext || last.Content != " " || last.OldNum != "2" || last.NewNum != "3" {
		t.Fatalf("expected one blank context row at old line 2 and new line 3, got %+v", last)
	}
}
