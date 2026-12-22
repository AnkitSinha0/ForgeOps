package builder

import (
	"strings"
	"testing"
	"time"

	"github.com/AnkitSinha0/forgeops/internal/git"
)

var allStrategies = map[string]git.Strategy{
	"go":     {Framework: git.FrameworkGo},
	"static": {Framework: git.FrameworkStatic},
	"npm":    {Framework: git.FrameworkNode, PackageManager: "npm", HasBuildScript: true},
	"pnpm":   {Framework: git.FrameworkNode, PackageManager: "pnpm", HasBuildScript: true},
	"yarn":   {Framework: git.FrameworkNode, PackageManager: "yarn", HasBuildScript: true},
	"bun":    {Framework: git.FrameworkNode, PackageManager: "bun", HasBuildScript: true},
}

// Every stage built from an Alpine image upgrades its OS packages first, keyed by the
// patch week so the build cache redoes it weekly. The Alpine images on Docker Hub
// carried fixable HIGH vulnerabilities when this was written (SECURITY_TESTING.md 7).
func TestEveryAlpineStageIsPatchedFirst(t *testing.T) {
	for name, s := range allStrategies {
		t.Run(name, func(t *testing.T) {
			df, err := Dockerfile(s, "2026-W52")
			if err != nil {
				t.Fatal(err)
			}
			// Every template starts with a comment line, so each "\nFROM " begins a
			// stage and the first piece is only the comment.
			stages := strings.Split(df, "\nFROM ")
			if len(stages) < 2 {
				t.Fatalf("no FROM in:\n%s", df)
			}
			for _, st := range stages[1:] {
				base := strings.Fields(st)[0]
				if !strings.Contains(base, "alpine") {
					continue
				}
				arg := strings.Index(st, "ARG FORGEOPS_PATCH_WEEK=2026-W52\n")
				up := strings.Index(st, "RUN apk upgrade --no-cache\n")
				if arg < 0 || up < 0 || arg > up {
					t.Fatalf("stage FROM %s is not patched (ARG then apk upgrade):\n%s", base, df)
				}
				// Nothing from the repository may run before the patch.
				if c := strings.Index(st, "COPY "); c >= 0 && c < up {
					t.Fatalf("stage FROM %s copies files before patching:\n%s", base, df)
				}
			}
		})
	}
}

// The static image is patched as root and then runs as nginx again, never as root.
func TestStaticImageSwitchesBackToItsUser(t *testing.T) {
	df, err := Dockerfile(git.Strategy{Framework: git.FrameworkStatic}, "2026-W52")
	if err != nil {
		t.Fatal(err)
	}
	last := df[strings.LastIndex(df, "USER "):]
	if !strings.HasPrefix(last, "USER nginx\n") {
		t.Fatalf("the final user is not nginx:\n%s", df)
	}
}

// The week is part of the text, so it must be exactly the shape PatchWeek produces.
func TestPatchWeekIsValidated(t *testing.T) {
	for _, bad := range []string{"", "2026-52", "2026-W5", "2026-W52\nRUN id", "latest"} {
		if _, err := Dockerfile(git.Strategy{Framework: git.FrameworkGo}, bad); err == nil {
			t.Errorf("patch week %q accepted", bad)
		}
	}
	if got := PatchWeek(time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)); got != "2026-W53" {
		t.Errorf("PatchWeek(2027-01-01) = %q, want 2026-W53 (ISO weeks belong to the year of their Thursday)", got)
	}
	if got := PatchWeek(time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)); got != "2026-W52" {
		t.Errorf("PatchWeek(2026-12-23) = %q, want 2026-W52", got)
	}
}
