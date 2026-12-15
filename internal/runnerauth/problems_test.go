package runnerauth

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestMergeProblems(t *testing.T) {
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	old := NewProblem("backend_missing")
	old.FirstSeen = now.Add(-time.Hour)
	oldProject := old
	oldProject.ProjectID = "one"
	newProject := NewProblem("backend_missing")
	newProject.ProjectID = "two"
	project := NewProblem("settings_invalid")
	project.ProjectID = "alpha"
	project.FirstSeen = now.Add(-2 * time.Hour)
	second := NewProblem("settings_invalid")
	second.ProjectID = "beta"
	for _, test := range []struct {
		name              string
		previous, current []Problem
		codes             []string
	}{
		{"new", nil, []Problem{NewProblem("tier_unavailable")}, []string{"tier_unavailable"}},
		{"continuing", []Problem{old}, []Problem{NewProblem("backend_missing")}, []string{"backend_missing"}},
		{"cleared", []Problem{old}, nil, []string{}},
		{"project failures remain distinct", []Problem{oldProject}, []Problem{newProject, oldProject}, []string{"backend_missing/one", "backend_missing/two"}},
		{"recovered project clears independently", []Problem{oldProject}, []Problem{newProject}, []string{"backend_missing/two"}},
		{"deduplicated and sorted", []Problem{old}, []Problem{NewProblem("tier_unavailable"), NewProblem("backend_missing"), NewProblem("backend_missing")}, []string{"backend_missing", "tier_unavailable"}},
		{"project problems retain separate timestamps", []Problem{project}, []Problem{second, project, second}, []string{"settings_invalid/alpha", "settings_invalid/beta"}},
		{"one project clears independently", []Problem{project, second}, []Problem{second}, []string{"settings_invalid/beta"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := MergeProblems(test.previous, test.current, now)
			codes := []string{}
			for _, p := range got {
				identity := p.Code
				if p.ProjectID != "" {
					identity += "/" + p.ProjectID
				}
				codes = append(codes, identity)
				want := now
				for _, previous := range test.previous {
					if p.Code == previous.Code && p.ProjectID == previous.ProjectID && !previous.FirstSeen.IsZero() {
						want = previous.FirstSeen
					}
				}
				if !p.FirstSeen.Equal(want) || p.Message == "" || p.FixHint == "" {
					t.Fatalf("problem = %+v", p)
				}
			}
			if !reflect.DeepEqual(codes, test.codes) {
				t.Fatalf("codes=%v want=%v", codes, test.codes)
			}
		})
	}
}

func TestValidateReportedProblems(t *testing.T) {
	for _, code := range []string{"tier_unavailable", "backend_missing", "backend_probe_failed", "host_service_unreachable", "settings_invalid", "keep_awake_failed", "platform_incompatible", "tool_missing", "home_project_unservable", "settings_rejected", "version_unsupported", "unknown"} {
		t.Run(code, func(t *testing.T) {
			want := code == "tier_unavailable" || code == "backend_missing" || code == "backend_probe_failed" || code == "host_service_unreachable" || code == "settings_invalid" || code == "keep_awake_failed" || code == "platform_incompatible" || code == "tool_missing"
			if got := ValidateReportedProblems([]Problem{NewProblem(code)}) == nil; got != want {
				t.Fatalf("valid=%v want=%v", got, want)
			}
		})
	}
	p := NewProblem("backend_missing")
	otherProject := p
	otherProject.ProjectID = "site"
	if err := ValidateReportedProblems([]Problem{p, otherProject}); err != nil {
		t.Fatalf("distinct project problems refused: %v", err)
	}
	for _, problems := range [][]Problem{{p, p}, {{Code: p.Code}}, {{Code: p.Code, Message: strings.Repeat("x", 1001), FixHint: p.FixHint}}} {
		if ValidateReportedProblems(problems) == nil {
			t.Fatalf("invalid problems accepted: %+v", problems)
		}
	}
}

func TestProblemDetails(t *testing.T) {
	for _, test := range []struct{ name, input, forbidden, required string }{
		{"API key", "OPENAI_API_KEY=sk-private-key failed", "sk-private-key", ""},
		{"SSHPASS environment assignment", "SSHPASS=fixture9\nError: MODULE_NOT_FOUND", "fixture9", "MODULE_NOT_FOUND"},
		{"non-secret BYPASS preserved", "BYPASS=ok9\nError: MODULE_NOT_FOUND", "never-present-sentinel", "BYPASS=ok9"},
		{"JSON", `{"access_token":"private-token", "error":"not signed in"}`, "private-token", "not signed in"},
		{"compact JSON", `{"access_token":"private-token","error":"MODULE_NOT_FOUND"}`, "private-token", "MODULE_NOT_FOUND"},
		{"JSON escaped quote", `{"access_token":"first\"second", "error":"MODULE_NOT_FOUND"}`, "second", "MODULE_NOT_FOUND"},
		{"bash xtrace apostrophe password", "+ PASSWORD='pa'\\''ss9'\nError: MODULE_NOT_FOUND", "ss9", "MODULE_NOT_FOUND"},
		{"bash xtrace apostrophe spaced password", "+ API_KEY='first'\\''second third'\nError: MODULE_NOT_FOUND", "third", "MODULE_NOT_FOUND"},
		{"bash xtrace export apostrophe password", "+ export 'DB_PASSWORD=exp1'\\''exp2 exp3'\nError: MODULE_NOT_FOUND", "exp3", "MODULE_NOT_FOUND"},
		{"bash xtrace backslash apostrophe password", "+ TOKEN='foo\\'\\''bar baz'\nError: MODULE_NOT_FOUND", "baz", "MODULE_NOT_FOUND"},
		{"bash xtrace flag apostrophe password", "+ cli --password 'arg1'\\''arg2 arg3'\nError: MODULE_NOT_FOUND", "arg3", "MODULE_NOT_FOUND"},
		{"header", "Authorization: Bearer private-token\nnot signed in", "private-token", "not signed in"},
		{"proxy authorization header", "Proxy-Authorization: Basic c2hvcnQ6cGFzcw==\nError: MODULE_NOT_FOUND", "c2hvcnQ6cGFzcw==", "MODULE_NOT_FOUND"},
		{"JSON cookie header", `{"headers":{"Cookie":"session=short123"},"error":"MODULE_NOT_FOUND"}`, "short123", "MODULE_NOT_FOUND"},
		{"JSON cookie header separate diagnostic", `{"headers":{"Cookie":"session=sep123"}}` + "\nError: MODULE_NOT_FOUND", "sep123", "MODULE_NOT_FOUND"},
		{"JSON cookie header array", `{"headers":{"Cookie":["session=arr123","other=arr456"]},"error":"MODULE_NOT_FOUND"}`, "arr123", "MODULE_NOT_FOUND"},
		{"JSON multiline cookie header array", "{\n  \"headers\": {\n    \"Cookie\": [\n      \"session=mlarr123\",\n      \"other=mlarr456\"\n    ]\n  }\n}\nError: MODULE_NOT_FOUND", "mlarr123", "MODULE_NOT_FOUND"},
		{"JSON multiline cookie header array second element", "{\n  \"headers\": {\n    \"Cookie\": [\n      \"session=mlarr123\",\n      \"other=mlarr456\"\n    ]\n  }\n}\nError: MODULE_NOT_FOUND", "mlarr456", "MODULE_NOT_FOUND"},
		{"JSON truncated multiline cookie header array", "{\n  \"headers\": {\n    \"Cookie\": [\n      \"session=truncarr123\",\n      \"other=truncarr456\"", "truncarr123", ""},
		{"unquoted multiline cookie header array", "Cookie: [\n  \"session=unqarr123\"\n]\nError: MODULE_NOT_FOUND", "unqarr123", "MODULE_NOT_FOUND"},
		{"JSON set-cookie header", `{"headers":{"Set-Cookie":"sid=set123; HttpOnly"},"error":"MODULE_NOT_FOUND"}`, "set123", "MODULE_NOT_FOUND"},
		{"JSON authorization header", `{"headers":{"Authorization":"Basic YXV0aDoxMjM="},"error":"MODULE_NOT_FOUND"}`, "YXV0aDoxMjM=", "MODULE_NOT_FOUND"},
		{"JSON proxy-authorization header", `{"headers":{"Proxy-Authorization":"Basic cHJveHk6MTIz"},"error":"MODULE_NOT_FOUND"}`, "cHJveHk6MTIz", "MODULE_NOT_FOUND"},
		{"JSON header name/value cookie record", `{"headers":[{"name":"Cookie","value":"session=nv123"}],"error":"MODULE_NOT_FOUND"}`, "nv123", "MODULE_NOT_FOUND"},
		{"JSON header value/name cookie record", `{"headers":[{"name":"Accept","value":"application/json"},{"value":"session=rev123","name":"Cookie"}],"error":"MODULE_NOT_FOUND"}`, "rev123", "MODULE_NOT_FOUND"},
		{"JSON header name/value cookie preserves non-secret header", `{"headers":[{"name":"Accept","value":"application/json"},{"value":"session=rev123","name":"Cookie"}],"error":"MODULE_NOT_FOUND"}`, "rev123", "application/json"},
		{"JSON multiline header name/value cookie record", "{\n  \"headers\": [\n    {\n      \"name\": \"Cookie\",\n      \"value\": \"session=mlnv123\"\n    }\n  ]\n}\nError: MODULE_NOT_FOUND", "mlnv123", "MODULE_NOT_FOUND"},
		{"JSON header name/value set-cookie record", `{"headers":[{"name":"Set-Cookie","value":"sid=nvset123; HttpOnly"}],"error":"MODULE_NOT_FOUND"}`, "nvset123", "MODULE_NOT_FOUND"},
		{"JSON header name/value authorization record", `{"headers":[{"key":"Authorization","value":"Basic bmV3OjEyMw=="}],"error":"MODULE_NOT_FOUND"}`, "bmV3OjEyMw==", "MODULE_NOT_FOUND"},
		{"JSON header name/values array cookie record", `{"headers":[{"header":"Cookie","values":["session=nva123","other=nva456"]}],"error":"MODULE_NOT_FOUND"}`, "nva456", "MODULE_NOT_FOUND"},
		{"JSON header tuple cookie record", `{"headers":[["Cookie","session=tup123"],["Accept","text/plain"]],"error":"MODULE_NOT_FOUND"}`, "tup123", "MODULE_NOT_FOUND"},
		{"JSON header tuple preserves non-secret header", `{"headers":[["Cookie","session=tup123"],["Accept","text/plain"]],"error":"MODULE_NOT_FOUND"}`, "tup123", "text/plain"},
		{"argument", "codex --api-key private-key login status", "private-key", "login status"},
		{"single-quoted argument", "cli --password 'first second'\nError: MODULE_NOT_FOUND", "second", "MODULE_NOT_FOUND"},
		{"double-quoted argument", `cli --token "alpha beta"` + "\nError: MODULE_NOT_FOUND", "beta", "MODULE_NOT_FOUND"},
		{"escaped double-quoted argument", `cli --password "first\"second"` + "\nError: MODULE_NOT_FOUND", "second", "MODULE_NOT_FOUND"},
		{"URL", "https://user:private-password@example.test failed", "private-password", "failed"},
		{"URL apostrophe password", "https://user:pa'ss9@example.test/org/repo.git\nError: MODULE_NOT_FOUND", "pa'ss9", "MODULE_NOT_FOUND"},
		{"postgres URL", "DATABASE_URL=postgres://app:dbpass9@db.example.com:5432/detent\nError: MODULE_NOT_FOUND", "dbpass9", "MODULE_NOT_FOUND"},
		{"postgres URL apostrophe password", "DATABASE_URL=postgres://app:db'pw9@db.example.com:5432/detent\nError: MODULE_NOT_FOUND", "db'pw9", "MODULE_NOT_FOUND"},
		{"redis URL", "redis://:rdpw7@cache.example.com:6379/0\nError: MODULE_NOT_FOUND", "rdpw7", "MODULE_NOT_FOUND"},
		{"long field name", "ARTIFACTORY_DEPLOYMENT_ACCESS_TOKEN='short-value'\nError: MODULE_NOT_FOUND", "short-value", "MODULE_NOT_FOUND"},
		{"unquoted leading comma", "PASSWORD=,sample\nError: MODULE_NOT_FOUND", "sample", "MODULE_NOT_FOUND"},
		{"unquoted embedded comma", "PASSWORD=first,second\nError: MODULE_NOT_FOUND", "second", "MODULE_NOT_FOUND"},
		{"quoted assignment comma suffix", "PASSWORD='example phrase',suffix9\nError: MODULE_NOT_FOUND", "suffix9", "MODULE_NOT_FOUND"},
		{"quoted flag comma suffix", `cli --password "quoted phrase",flagsuffix9` + "\nError: MODULE_NOT_FOUND", "flagsuffix9", "MODULE_NOT_FOUND"},
		{"multiline single-quoted password", "+ PASSWORD='line1\nmlpass2'\nError: MODULE_NOT_FOUND", "mlpass2", "MODULE_NOT_FOUND"},
		{"multiline double-quoted password", `PASSWORD="line1` + "\n" + `mlpass3"` + "\nError: MODULE_NOT_FOUND", "mlpass3", "MODULE_NOT_FOUND"},
		{"multiline export single-quoted password", "+ export 'DB_PASSWORD=exp1\nexp2'\nError: MODULE_NOT_FOUND", "exp2", "MODULE_NOT_FOUND"},
		{"multiline flag single-quoted password", "+ cli --password 'arg1\narg2'\nError: MODULE_NOT_FOUND", "arg2", "MODULE_NOT_FOUND"},
		{"multiline apostrophe password", "+ PASSWORD='line1\npa'\\''mlpass4'\nError: MODULE_NOT_FOUND", "mlpass4", "MODULE_NOT_FOUND"},
		{"unclosed single-quoted password preserves later diagnostic", "+ PASSWORD='unclosed\nError: MODULE_NOT_FOUND", "unclosed", "MODULE_NOT_FOUND"},
		{"unclosed double-quoted password preserves later diagnostic", "+ PASSWORD=\"unclosed\nError: MODULE_NOT_FOUND", "unclosed", "MODULE_NOT_FOUND"},
		{"curl --user basic auth", "+ curl --user alice:s3cr3t https://example.com\nError: MODULE_NOT_FOUND", "s3cr3t", "MODULE_NOT_FOUND"},
		{"curl --user= basic auth", "+ curl --user=alice:eqpass9 https://example.com\nError: MODULE_NOT_FOUND", "eqpass9", "MODULE_NOT_FOUND"},
		{"curl --user quoted basic auth", "+ curl --user 'alice:qpass9' https://example.com\nError: MODULE_NOT_FOUND", "qpass9", "MODULE_NOT_FOUND"},
		{"curl --user double-quoted basic auth", `+ curl --user "alice:dqpass9" https://example.com` + "\nError: MODULE_NOT_FOUND", "dqpass9", "MODULE_NOT_FOUND"},
		{"curl -u basic auth", "+ curl -u alice:shpass9 https://example.com\nError: MODULE_NOT_FOUND", "shpass9", "MODULE_NOT_FOUND"},
		{"curl -u attached basic auth", "+ curl -ualice:atpass9 https://example.com\nError: MODULE_NOT_FOUND", "atpass9", "MODULE_NOT_FOUND"},
		{"curl -u quoted basic auth", "+ curl -u 'alice:sqpass9' https://example.com\nError: MODULE_NOT_FOUND", "sqpass9", "MODULE_NOT_FOUND"},
		{"curl --proxy-user basic auth", "+ curl --proxy-user proxy:pxpass9 https://example.com\nError: MODULE_NOT_FOUND", "pxpass9", "MODULE_NOT_FOUND"},
		{"curl -U basic auth", "+ curl -U proxy:pxpass8 https://example.com\nError: MODULE_NOT_FOUND", "pxpass8", "MODULE_NOT_FOUND"},
		{"non-credential -u flag preserved", "+ git push -u origin main\nError: MODULE_NOT_FOUND", "", "origin"},
		{"curl --cookie quoted session", "+ curl --cookie 'session=short123' https://example.com\nError: MODULE_NOT_FOUND", "short123", "MODULE_NOT_FOUND"},
		{"curl --cookie= session", "+ curl --cookie=session=ckeq123 https://example.com\nError: MODULE_NOT_FOUND", "ckeq123", "MODULE_NOT_FOUND"},
		{"curl --cookie double-quoted session", `+ curl --cookie "session=ckdq123" https://example.com` + "\nError: MODULE_NOT_FOUND", "ckdq123", "MODULE_NOT_FOUND"},
		{"curl -b quoted session", "+ curl -b 'session=ckshort456' https://example.com\nError: MODULE_NOT_FOUND", "ckshort456", "MODULE_NOT_FOUND"},
		{"non-credential -b flag preserved", "+ git checkout -b feature-branch\nError: MODULE_NOT_FOUND", "", "feature-branch"},
		{"npmrc scoped _auth", "//registry.example.org/:_auth=dXNlcjpwdw==\nError: MODULE_NOT_FOUND", "dXNlcjpwdw==", "MODULE_NOT_FOUND"},
		{"npmrc quoted _auth", `//registry.example.org/:_auth="dXNlcjpwdw=="` + "\nError: MODULE_NOT_FOUND", "dXNlcjpwdw==", "MODULE_NOT_FOUND"},
		{"npmrc unscoped _auth", "_auth=dXNlcjpwdw==\nError: MODULE_NOT_FOUND", "dXNlcjpwdw==", "MODULE_NOT_FOUND"},
		{"netrc password", "machine registry.example.org login build password fixture-pass\nError: MODULE_NOT_FOUND", "fixture-pass", "MODULE_NOT_FOUND"},
		{"netrc multiline password", "machine registry.example.org\n  login build\n  password netrc-ml-pass\nError: MODULE_NOT_FOUND", "netrc-ml-pass", "MODULE_NOT_FOUND"},
		{"netrc truncated machine line", "[output truncated]\n  login build\n  password netrc-trunc-pass\nError: MODULE_NOT_FOUND", "netrc-trunc-pass", "MODULE_NOT_FOUND"},
		{"netrc truncated standalone password line", "[output truncated]\n  password netrc-only-pass\nError: MODULE_NOT_FOUND", "netrc-only-pass", "MODULE_NOT_FOUND"},
		{"netrc default password", "default login build password netrc-def-pass\nError: MODULE_NOT_FOUND", "netrc-def-pass", "MODULE_NOT_FOUND"},
		{"YAML literal block password", "password: |\n  ymlpass1\nError: MODULE_NOT_FOUND", "ymlpass1", "MODULE_NOT_FOUND"},
		{"YAML folded block password with sibling", "auth:\n  password: >-\n    ymlfold1\n    ymlfold2\n  user: kept-user\nError: MODULE_NOT_FOUND", "ymlfold2", "kept-user"},
		{"YAML literal block password with blank line", "password: |+\n  ymlblk1\n\n  ymlblk2\nError: MODULE_NOT_FOUND", "ymlblk2", "MODULE_NOT_FOUND"},
		{"YAML literal block with indent indicator and comment", "token: |2- # secret\n  ymlind1\nError: MODULE_NOT_FOUND", "ymlind1", "MODULE_NOT_FOUND"},
		{"YAML list item literal block password", "- password: |\n    ymllist1\n- next: kept-item\nError: MODULE_NOT_FOUND", "ymllist1", "kept-item"},
		{"YAML non-secret literal block preserved", "notes: |\n  keep-note\nError: MODULE_NOT_FOUND", "", "keep-note"},
		{"YAML inline comment before indented password", "password: # configured by CI\n  samplepass\nError: MODULE_NOT_FOUND", "samplepass", "MODULE_NOT_FOUND"},
		{"YAML inline comment and comment line before indented password", "password: # configured by CI\n  # rotated weekly\n  samplepass\nError: MODULE_NOT_FOUND", "samplepass", "MODULE_NOT_FOUND"},
		{"YAML comment line after bare key before indented password", "password:\n  # configured by CI\n  samplepass\nError: MODULE_NOT_FOUND", "samplepass", "MODULE_NOT_FOUND"},
		{"YAML inline comment before indented cookie", "cookie: # configured by CI\n  session=short123\nError: MODULE_NOT_FOUND", "short123", "MODULE_NOT_FOUND"},
		{"bounded", strings.Repeat("error ", 600), "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := SanitizeProblem(Problem{ErrorOutput: test.input, Check: test.input})
			if len(p.ErrorOutput) > 2000 || len(p.Check) > 2000 {
				t.Fatal("output was not bounded")
			}
			if test.forbidden != "" && strings.Contains(p.ErrorOutput+p.Check, test.forbidden) {
				t.Fatalf("credential %q was reported in %q / %q", test.forbidden, p.ErrorOutput, p.Check)
			}
			if test.required != "" && (!strings.Contains(p.ErrorOutput, test.required) || !strings.Contains(p.Check, test.required)) {
				t.Fatalf("diagnostic %q was lost in %q / %q", test.required, p.ErrorOutput, p.Check)
			}
		})
	}
	for _, test := range []struct {
		name      string
		input     string
		forbidden []string
		required  string
	}{
		{
			name:      "YAML multiword plain scalar password",
			input:     "password: correct horse battery staple\nError: MODULE_NOT_FOUND",
			forbidden: []string{"correct", "horse", "battery", "staple"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "YAML indented multiword plain scalar password",
			input:     "password:\n  correct horse battery staple\nError: MODULE_NOT_FOUND",
			forbidden: []string{"correct", "horse", "battery", "staple"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "YAML inline comment before indented multiword plain scalar password",
			input:     "password: # configured by CI\n  correct horse battery staple\nError: MODULE_NOT_FOUND",
			forbidden: []string{"correct", "horse", "battery", "staple"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "YAML flow mapping multiword plain scalar password",
			input:     "{password: correct horse battery staple, error: MODULE_NOT_FOUND}",
			forbidden: []string{"correct", "horse", "battery", "staple"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "YAML block mapping comma plain scalar password",
			input:     "password: alpha,bravo\nError: MODULE_NOT_FOUND",
			forbidden: []string{"alpha", "bravo"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "YAML block mapping leading comma plain scalar password",
			input:     "password: ,bravo\nError: MODULE_NOT_FOUND",
			forbidden: []string{"bravo"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "YAML indented comma plain scalar password",
			input:     "password:\n  alpha,bravo\nError: MODULE_NOT_FOUND",
			forbidden: []string{"alpha", "bravo"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "YAML folded multiline plain scalar password",
			input:     "password: alpha\n  bravo\nError: MODULE_NOT_FOUND",
			forbidden: []string{"alpha", "bravo"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "YAML indented multiline plain scalar password",
			input:     "password:\n  alpha\n  bravo\nError: MODULE_NOT_FOUND",
			forbidden: []string{"alpha", "bravo"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "YAML nested multiline plain scalar password preserves sibling",
			input:     "auth:\n  password: alpha\n    bravo\n  error: MODULE_NOT_FOUND",
			forbidden: []string{"alpha", "bravo"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "JSON object credential",
			input:     `{"credentials":{"user":"ci","pass":"fixture-word"}}` + "\nError: MODULE_NOT_FOUND",
			forbidden: []string{"fixture-word"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "JSON nested object credential preserves sibling",
			input:     `{"credentials":{"user":"ci","nested":{"note":"a\"}b"},"pass":"fixture-word"},"error":"MODULE_NOT_FOUND"}`,
			forbidden: []string{"fixture-word"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "YAML passphrase plain scalar",
			input:     "passphrase: example phrase\nError: MODULE_NOT_FOUND",
			forbidden: []string{"example", "phrase"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "env and flag passphrase",
			input:     "ssh_passphrase=example --passphrase 'second phrase'\nError: MODULE_NOT_FOUND",
			forbidden: []string{"example", "second", "phrase"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "Docker config auths credential",
			input:     `{"auths":{"registry.example.com":{"auth":"dXNlcjpwdw=="}}}` + "\nError: MODULE_NOT_FOUND",
			forbidden: []string{"dXNlcjpwdw=="},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "YAML auth scalar credential preserves sibling mapping",
			input:     "auths:\n  registry.example.com:\n    auth: dXNlcjpwdw==\nauth:\n  user: yml-user-kept\nError: MODULE_NOT_FOUND",
			forbidden: []string{"dXNlcjpwdw=="},
			required:  "yml-user-kept",
		},
		{
			name:      "ODBC connection string password",
			input:     "DSN=example;UID=runner;PWD=short-pass\nError: MODULE_NOT_FOUND",
			forbidden: []string{"short-pass"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "ODBC connection string trailing multiword password",
			input:     "DSN=example;UID=runner;PWD=alpha beta\nError: MODULE_NOT_FOUND",
			forbidden: []string{"alpha beta", "alpha", "beta"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "ODBC connection string comma password",
			input:     "DSN=example;UID=runner;PWD=alpha,bravo\nError: MODULE_NOT_FOUND",
			forbidden: []string{"alpha,bravo", "alpha", "bravo"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "ODBC connection string leading comma password",
			input:     "PWD=alpha,bravo;UID=runner;DSN=example\nError: MODULE_NOT_FOUND",
			forbidden: []string{"alpha,bravo", "alpha", "bravo"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "JSON ODBC connection string comma password",
			input:     `{"conn":"DSN=example;UID=runner;PWD=alpha,bravo","error":"MODULE_NOT_FOUND"}`,
			forbidden: []string{"alpha,bravo", "alpha", "bravo"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "ODBC connection string braced and leading password",
			input:     "PWD=lead-pass;UID=runner;DSN=example\nDriver={ODBC Driver 18};Server=db.example.com;PWD={brace;pass};Encrypt=yes\nError: MODULE_NOT_FOUND",
			forbidden: []string{"lead-pass", "brace;pass", "brace", "pass"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "ODBC connection string leading password before custom attribute",
			input:     "PWD=lead-pass;App=runner;DSN=example\nError: MODULE_NOT_FOUND",
			forbidden: []string{"lead-pass"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "ODBC connection string repeated leading passwords",
			input:     "PWD=first-pass;App=runner;PWD=second-pass;DSN=example\nError: MODULE_NOT_FOUND",
			forbidden: []string{"first-pass", "second-pass"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:     "Unix PWD environment variable preserved",
			input:    "PWD=/tmp/example-workspace\nError: MODULE_NOT_FOUND",
			required: "PWD=/tmp/example-workspace",
		},
		{
			name:     "Unix PWD with shell semicolon preserved",
			input:    "PWD=/tmp/example-workspace; echo ok\nError: MODULE_NOT_FOUND",
			required: "PWD=/tmp/example-workspace",
		},
		{
			name:     "Unix OLDPWD environment variable preserved",
			input:    "OLDPWD=/tmp/example-prev\nError: MODULE_NOT_FOUND",
			required: "OLDPWD=/tmp/example-prev",
		},
		{
			name:      "MYSQL_PWD environment assignment",
			input:     "MYSQL_PWD=fixture\nError: MODULE_NOT_FOUND",
			forbidden: []string{"fixture"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "prefixed pwd key and flag",
			input:     "mysql-pwd: fixture1\ncli --db-pwd fixture2\nError: MODULE_NOT_FOUND",
			forbidden: []string{"fixture1", "fixture2"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "Maven settings XML password",
			input:     "<settings><servers><server><id>repo</id><password>fixture</password></server></servers></settings>\nError: MODULE_NOT_FOUND",
			forbidden: []string{"fixture"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "XML multiline and unclosed password",
			input:     "<passphrase>\n  line-one\n  line-two\n</passphrase>\nError: MODULE_NOT_FOUND\n<apiKey>truncated-tail",
			forbidden: []string{"line-one", "line-two", "truncated-tail"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "PostgreSQL pgpass line",
			input:     "db:5432:app:user:sample9\nError: MODULE_NOT_FOUND",
			forbidden: []string{"sample9"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "PostgreSQL pgpass wildcard and prefix",
			input:     "*:5432:*:postgres:wild-pw\nentry db.internal:6432:prod:svc:embed9\nError: MODULE_NOT_FOUND",
			forbidden: []string{"wild-pw", "embed9"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "PostgreSQL pgpass database name with space",
			input:     "db:5432:team db:role:sample9\nentry db:5432:team db:app role:embed9\nError: MODULE_NOT_FOUND",
			forbidden: []string{"sample9", "embed9"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "PostgreSQL pgpass leading space in database or role",
			input:     "db:5432: team:role:sample9\ndb:5432:team: role:rolepw9\nentry db:5432: team: role:embed9\nError: MODULE_NOT_FOUND",
			forbidden: []string{"sample9", "rolepw9", "embed9"},
			required:  "MODULE_NOT_FOUND",
		},
		{
			name:      "PostgreSQL pgpass prefixed multiword password",
			input:     "notice db:5432:app:user:first second\nError: MODULE_NOT_FOUND",
			forbidden: []string{"first", "second"},
			required:  "MODULE_NOT_FOUND",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := SanitizeProblem(Problem{ErrorOutput: test.input, Check: test.input})
			for _, word := range test.forbidden {
				if strings.Contains(p.ErrorOutput+p.Check, word) {
					t.Fatalf("credential word %q was reported in %q / %q", word, p.ErrorOutput, p.Check)
				}
			}
			if !strings.Contains(p.ErrorOutput, test.required) || !strings.Contains(p.Check, test.required) {
				t.Fatalf("diagnostic %q was lost in %q / %q", test.required, p.ErrorOutput, p.Check)
			}
		})
	}
	now := time.Now()
	a := NewProblem("backend_missing")
	a.Subject = "codex"
	a.Check = "codex login status"
	a.ReportedAt = now.Add(-time.Minute)
	b := a
	b.Subject = "claude"
	problems := MergeProblems(nil, []Problem{a, b}, now)
	if len(problems) != 2 || !problems[0].ReportedAt.Equal(a.ReportedAt) {
		t.Fatalf("distinct reports lost: %+v", problems)
	}
	if err := ValidateReportedProblems(problems); err != nil {
		t.Fatal(err)
	}
	read := MergeProblems(problems, problems, now.Add(time.Hour))
	if !read[0].ReportedAt.Equal(a.ReportedAt) {
		t.Fatal("read refreshed report time")
	}
}
