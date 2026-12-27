package api

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"dockback/internal/backup"
)

func TestProjectDirectoryPreviewChecksSelectedTargetOncePerSelectedPath(t *testing.T) {
	dirs := map[string]string{"db": "/srv/project", "app": "/srv/project", "omitted": "/srv/other", "fresh": "/srv/fresh"}
	selected := []backup.StackPlanEntry{{Service: "db"}, {Service: "app"}, {Service: "fresh"}}
	checked := map[string]int{}
	warnings := projectDirectoryWarnings(context.Background(), "target-node", dirs, selected, func(ctx context.Context, node, path string) error {
		if node != "target-node" {
			t.Fatalf("checked source instead of target: %s", node)
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > projectDirPlanTimeout {
			t.Fatal("preview has no bounded probe budget")
		}
		checked[path]++
		if path == "/srv/project" {
			return errors.New("project path is an ordinary file, not a directory")
		}
		return nil // both an existing directory and an absent directory are usable
	})
	if len(checked) != 2 || checked["/srv/project"] != 1 || checked["/srv/other"] != 0 {
		t.Fatalf("probes=%v", checked)
	}
	if len(warnings) != 1 || warnings[0].Path != "/srv/project" || len(warnings[0].Services) != 2 || !strings.Contains(warnings[0].Problem, "ordinary file") {
		t.Fatalf("warnings=%+v", warnings)
	}
}

func TestProjectDirectoryPreviewReportsUnknownAfterBudgetExpires(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	warnings := projectDirectoryWarnings(ctx, "target", map[string]string{"app": "/srv/app"}, []backup.StackPlanEntry{{Service: "app"}}, func(context.Context, string, string) error {
		t.Fatal("a canceled preview must not launch another probe")
		return nil
	})
	if len(warnings) != 1 || warnings[0].Problem != context.Canceled.Error() {
		t.Fatalf("warnings=%+v", warnings)
	}
}
