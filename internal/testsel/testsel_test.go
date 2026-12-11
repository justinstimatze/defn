package testsel

import (
	"strings"
	"testing"
)

func TestIsRunnableTestName_FollowsGoTestNamingRule(t *testing.T) {
	for name, want := range map[string]bool{
		"Test": true, "TestAdd": true, "Test_add": true, "FuzzParse": true, "ExampleAdd": true,
		"Testify": false, "helper": false, "TestingT": false, "Examples": false,
	} {
		if got := IsRunnableTestName(name); got != want {
			t.Errorf("IsRunnableTestName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestParseDiffHunks_AddedChangedAndDeletedLines(t *testing.T) {
	diff := `diff --git a/a/a.go b/a/a.go
index 1..2 100644
--- a/a/a.go
+++ b/a/a.go
@@ -3 +3 @@ func Add(x, y int) int {
-	return x + y
+	return y + x
@@ -10,2 +10,0 @@
-gone
-gone
diff --git a/b/b.go b/b/b.go
deleted file mode 100644
--- a/b/b.go
+++ /dev/null
@@ -1,3 +0,0 @@
-package b
diff --git a/c/c.go b/c/c.go
--- a/c/c.go
+++ b/c/c.go
@@ -0,0 +1,3 @@
+package c
`
	got := ParseDiffHunks(diff)
	if !got["a/a.go"][3] || len(got["a/a.go"]) != 3 || !got["a/a.go"][10] || !got["a/a.go"][11] {
		t.Errorf("a/a.go lines = %v, want {3, 10, 11} (a pure deletion marks both neighbours)", got["a/a.go"])
	}
	if _, ok := got["b/b.go"]; ok {
		t.Errorf("a deleted file must not appear: %v", got)
	}
	if c := got["c/c.go"]; len(c) != 3 || !c[1] || !c[3] {
		t.Errorf("c/c.go lines = %v, want {1,2,3}", c)
	}
}

func TestTestSelectionCommands_GroupsByPackageAndCapsLongLists(t *testing.T) {
	sel := &Selection{ByPkg: map[string][]string{
		".":            {"TestRoot"},
		"internal/big": {"TestA", "TestB", "TestC"},
		"pkg/a":        {"TestX", "TestY"},
	}}
	sel.ByPkg["evil;rm -rf ~"] = []string{"TestPwn"}
	sel.ByPkg["a b/$(x)"] = []string{"TestPwn2"}
	got := sel.Commands(2)
	want := []string{
		"go test . -run '^(TestRoot)$'",
		"go test ./internal/big   # 3 tests",
		"go test ./pkg/a -run '^(TestX|TestY)$'",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("commands =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if (&Selection{ByPkg: map[string][]string{}}).HookContext(400) != "" {
		t.Error("an empty selection must produce no hook note (the hook stays silent)")
	}
	note := sel.HookContext(150)
	if len(note) > 150 {
		t.Errorf("hookContext ignored its byte budget: %d bytes", len(note))
	}
	if !strings.Contains(note, "run `defn tests` for the full list") {
		t.Errorf("an over-budget note must point at `defn tests` for the rest, got %q", note)
	}
	for _, l := range strings.Split(strings.TrimSpace(note), "\n") {
		if strings.Contains(l, "-run '^(") && !strings.HasSuffix(l, ")$'") {
			t.Errorf("a go test command was cut mid-line: %q", l)
		}
	}
}
