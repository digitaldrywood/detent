package securityaudit

import "testing"

func TestIsNonSecuritySurfacePath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		path string
		want bool
	}{
		{path: "internal/runner/security_audit_test.go", want: true},
		{path: "web/app.test.ts", want: true},
		{path: "web/app.test.tsx", want: true},
		{path: "web/app.test.js", want: true},
		{path: "web/app.test.jsx", want: true},
		{path: "web/app.spec.ts", want: true},
		{path: "web/app.spec.tsx", want: true},
		{path: "web/app.spec.js", want: true},
		{path: "web/app.spec.jsx", want: true},
		{path: "test/helpers/setup.go", want: true},
		{path: "tests/e2e/login.ts", want: true},
		{path: "web/src/__tests__/login.tsx", want: true},
		{path: "internal/parser/testdata/sample.json", want: true},
		{path: "web/views/dashboard_templ.go", want: true},
		{path: "api/v1/service.pb.go", want: true},
		{path: "internal/store/queries.sql.go", want: true},
		{path: "internal/api/types.gen.go", want: true},
		{path: "web/src/schema.generated.ts", want: true},
		{path: "package-lock.json", want: true},
		{path: "web/pnpm-lock.yaml", want: true},
		{path: "yarn.lock", want: true},
		{path: "go.sum", want: true},
		{path: "Cargo.lock", want: true},
		{path: "web/__snapshots__/card.snap", want: true},
		{path: "README.md", want: true},
		{path: "docs/architecture/overview.md", want: true},
		{path: "notes.txt", want: true},
		{path: "LICENSE", want: true},
		{path: "LICENSE-MIT", want: true},
		{path: "internal/auth/handler.go", want: false},
		{path: "internal/testutil/fixture.go", want: false},
		{path: "web/views/dashboard.templ", want: false},
		{path: "internal/hubserver/postgres/migrations/20260101_init.sql", want: false},
		{path: "go.mod", want: false},
		{path: "package.json", want: false},
		{path: "detent.yaml", want: false},
		{path: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			t.Parallel()
			if got := IsNonSecuritySurfacePath(tt.path); got != tt.want {
				t.Fatalf("IsNonSecuritySurfacePath(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}

func TestFilterAuditableDiff(t *testing.T) {
	t.Parallel()
	goSection := "diff --git a/internal/auth/handler.go b/internal/auth/handler.go\n@@ -1 +1 @@\n-old\n+new\n"
	testSection := "diff --git a/internal/auth/handler_test.go b/internal/auth/handler_test.go\n@@ -1 +1 @@\n+test\n"
	docSection := "diff --git a/README.md b/README.md\n@@ -1 +1 @@\n+docs\n"
	genSection := "diff --git a/internal/store/queries.sql.go b/internal/store/queries.sql.go\n@@ -1 +1 @@\n+generated\n"
	spaceDocSection := "diff --git a/docs/release notes.md b/docs/release notes.md\n@@ -1 +1 @@\n+notes\n"
	renameToProd := "diff --git a/internal/auth/helper_test.go b/internal/auth/helper.go\nrename from internal/auth/helper_test.go\nrename to internal/auth/helper.go\n"
	renameToTest := "diff --git a/internal/auth/helper.go b/internal/auth/helper_test.go\nrename from internal/auth/helper.go\nrename to internal/auth/helper_test.go\n"
	renameTestToTest := "diff --git a/internal/auth/old_test.go b/internal/auth/new_test.go\nrename from internal/auth/old_test.go\nrename to internal/auth/new_test.go\n"

	tests := []struct {
		name  string
		patch string
		want  string
	}{
		{name: "empty patch", patch: "", want: ""},
		{name: "bare hunk without git header kept", patch: "+change\n", want: "+change\n"},
		{name: "only non-security files filtered to empty", patch: testSection + docSection + genSection + spaceDocSection + renameTestToTest, want: ""},
		{name: "mixed diff retains only security surface", patch: testSection + goSection + docSection + genSection, want: goSection},
		{name: "rename from test to prod kept", patch: renameToProd, want: renameToProd},
		{name: "rename from prod to test kept", patch: renameToTest, want: renameToTest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := FilterAuditableDiff(tt.patch); got != tt.want {
				t.Fatalf("FilterAuditableDiff() = %q, want %q", got, tt.want)
			}
		})
	}
}
