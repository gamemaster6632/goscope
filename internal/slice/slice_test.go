package slice_test

import (
	"strings"
	"testing"

	"github.com/local/goscope/internal/loader"
	"github.com/local/goscope/internal/slice"
)

func TestSliceExtractsOnlyTargetDeclAndInternalDeps(t *testing.T) {
	ws, err := loader.Load(loader.Options{
		Dir:          "../..",
		Patterns:     []string{"./internal/budget", "./internal/outline"},
		IncludeTests: false,
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	out, err := slice.Render(ws, "outline.Render", slice.Options{
		MaxBytes:    4000,
		IncludeDeps: true,
	})
	if err != nil {
		t.Fatalf("slice.Render: %v", err)
	}

	if !strings.HasPrefix(out, "SLICE Render @ internal/outline/outline.go:") {
		t.Errorf("unexpected header:\n%s", out)
	}
	if !strings.Contains(out, "func Render(ws *loader.Workspace, opts Options) string") {
		t.Errorf("missing target signature:\n%s", out)
	}
	if strings.Contains(out, "func formatGenDecl(") {
		t.Errorf("slice leaked unrelated declaration formatGenDecl:\n%s", out)
	}
	if !strings.Contains(out, "USES_INTERNAL:") || !strings.Contains(out, "internal/budget.New") {
		t.Errorf("expected internal dep internal/budget.New:\n%s", out)
	}
}
