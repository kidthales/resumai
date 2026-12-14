package gate0_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kidthales/resumai/internal/gate0"
)

func TestVerifyWorkflowsDir_LiveRepoWorkflows(t *testing.T) {
	t.Parallel()

	wfDir := filepath.Join("..", "..", ".github", "workflows")
	violations, err := gate0.VerifyWorkflowsDir(wfDir)
	if err != nil {
		t.Fatalf("VerifyWorkflowsDir(%q) error: %v", wfDir, err)
	}
	if len(violations) != 0 {
		t.Fatalf("expected zero Gate 0 violations on repo workflows, got: %v", violations)
	}
}

func TestVerifyWorkflowsDir_Errors(t *testing.T) {
	t.Parallel()

	t.Run("missing_dir", func(t *testing.T) {
		t.Parallel()
		_, err := gate0.VerifyWorkflowsDir(filepath.Join(t.TempDir(), "does-not-exist"))
		if err == nil || !strings.Contains(err.Error(), "Workflows directory not found") {
			t.Fatalf("expected missing directory error, got %v", err)
		}
	})

	t.Run("empty_dir", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		_, err := gate0.VerifyWorkflowsDir(dir)
		if err == nil || !strings.Contains(err.Error(), "no workflow files") {
			t.Fatalf("expected empty workflow dir error, got %v", err)
		}
	})
}

func TestVerifyWorkflowYAML_Matrix(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		fileName    string
		yaml        string
		wantSubstrs []string
	}{
		{
			name:     "positive_non_canonical_with_block_and_inline_comments_and_sibling_job",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs: # jobs comment
  test-and-build:
    runs-on: ubuntu-latest
    strategy:
      fail-fast: false
    steps:
      - name: Checkout repository
        uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # pinned
        with:
          working-directory: ./sub
          env: ignored-action-input
      - name: Checkout flow with
        uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1
        with: { working-directory: ./sub2, env: also-ignored }
      - name: Install govulncheck
        run: go install golang.org/x/vuln/cmd/govulncheck@v1.11.0
      - name: Run CI Pipeline
        shell: pwsh
        continue-on-error: false
        run: ./scripts/ci-local.ps1 -CI # single source of truth
  notify:
    needs: [test-and-build]
    runs-on: ubuntu-latest
    env:
      WEBHOOK: ok
    steps:
      - name: "Dispatch consolidated status card to #dev-ci-builds"
        working-directory: ./notify-dir
        run: echo "done"
`,
		},
		{
			name:     "positive_flow_step_and_flow_steps_sequence",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    steps: [ { name: "Run CI", run: "./scripts/ci-local.ps1 -CI" } ]
`,
		},
		{
			name:     "negative_job_level_env_block_on_verify_job",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    env:
      GOFLAGS: "-mod=readonly"
    steps:
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
`,
			wantSubstrs: []string{
				"ci.yaml: verify job 'test-and-build' must not define job-level 'env:' override to preserve single-source contract.",
			},
		},
		{
			name:     "negative_job_level_env_flow_on_custom_canonical_job",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  custom-ci:
    runs-on: ubuntu-latest
    env: { CGO_ENABLED: "0" }
    steps:
      - name: Run CI
        run: pwsh -File ./scripts/ci-local.ps1 -CI
`,
			wantSubstrs: []string{
				"ci.yaml: verify job 'custom-ci' must not define job-level 'env:' override to preserve single-source contract.",
			},
		},
		{
			name:     "negative_workflow_level_env_after_jobs",
			fileName: "release.yaml",
			yaml: `---
name: Release
jobs:
  verify:
    uses: ./.github/workflows/ci.yaml
env:
  GOFLAGS: "-race"
`,
			wantSubstrs: []string{
				"release.yaml: workflow must not define 'env:' override on verify job(s) (verify) to preserve single-source contract.",
			},
		},
		{
			name:     "negative_flow_step_mapping_working_dir_and_env",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    steps:
      - { name: "Run CI", run: "./scripts/ci-local.ps1 -CI", working-directory: "./flow-dir", env: { FOO: "bar" } }
`,
			wantSubstrs: []string{
				"ci.yaml: canonical CI step 'Run CI' in job 'test-and-build' must not define 'working-directory:' ('./flow-dir') to preserve single-source contract.",
				"ci.yaml: canonical CI step 'Run CI' in job 'test-and-build' must not define 'env:' override to preserve single-source contract.",
			},
		},
		{
			name:     "negative_multiline_flow_mapping_and_flow_steps",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    steps: [
      {
        name: "Run CI",
        run: "./scripts/ci-local.ps1 -CI",
        working-directory: "./multi-flow"
      }
    ]
`,
			wantSubstrs: []string{
				"ci.yaml: canonical CI step 'Run CI' in job 'test-and-build' must not define 'working-directory:' ('./multi-flow') to preserve single-source contract.",
			},
		},
		{
			name:     "negative_quoted_keys",
			fileName: "ci.yaml",
			yaml: `---
name: CI
"defaults":
  "run":
    "working-directory": "./quoted-wf"
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    steps:
      - "name": "Run CI"
        "run": "./scripts/ci-local.ps1 -CI"
        "working-directory": "./quoted-step"
        'env':
          FOO: bar
`,
			wantSubstrs: []string{
				"ci.yaml: canonical CI step 'Run CI' in job 'test-and-build' must not define 'working-directory:' ('./quoted-step') to preserve single-source contract.",
				"ci.yaml: canonical CI step 'Run CI' in job 'test-and-build' must not define 'env:' override to preserve single-source contract.",
				"ci.yaml: workflow must not define 'defaults.run.working-directory' ('./quoted-wf') on verify job(s) (test-and-build) to preserve single-source contract.",
			},
		},
		{
			name:     "negative_yaml_anchor_and_merge_key_rejected",
			fileName: "ci.yaml",
			yaml: `---
name: CI
x-step-overrides: &inj
  working-directory: ./sub
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    steps:
      - name: Run CI
        <<: *inj
        run: ./scripts/ci-local.ps1 -CI
`,
			wantSubstrs: []string{
				"YAML anchors and aliases are prohibited",
				"YAML merge keys ('<<') are prohibited",
			},
		},
		{
			name:     "negative_duplicate_mapping_keys_rejected",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    steps:
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
        run: echo bypass
`,
			wantSubstrs: []string{
				`duplicate YAML mapping key "run"`,
			},
		},
		{
			name:     "negative_multiple_yaml_documents_rejected",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    steps:
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
---
name: Shadow
`,
			wantSubstrs: []string{
				"multiple YAML documents are prohibited",
			},
		},
		{
			name:     "negative_invalid_yaml_fails_closed",
			fileName: "ci.yaml",
			yaml:     "jobs:\n  test-and-build:\n    steps: [unclosed\n",
			wantSubstrs: []string{
				"ci.yaml: invalid YAML:",
			},
		},
		{
			name:     "negative_step_and_job_if_continue_on_error_and_fail_fast_regressions",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    if: github.ref == 'refs/heads/main'
    continue-on-error: ${{ inputs.soft_fail }}
    strategy:
      fail-fast: true
    steps:
      - name: Run CI
        if: always()
        continue-on-error: true
        run: ./scripts/ci-local.ps1 -CI
`,
			wantSubstrs: []string{
				"canonical CI step 'Run CI' in job 'test-and-build' must not define 'if:' conditional ('always()')",
				"canonical CI step 'Run CI' in job 'test-and-build' must not define 'continue-on-error: true'",
				"verify job 'test-and-build' must not define job-level 'if:' conditional",
				"verify job 'test-and-build' must not define job-level 'continue-on-error: true'",
				"verify job 'test-and-build' must not set 'strategy.fail-fast: true'",
			},
		},
		{
			name:     "negative_unallowlisted_inline_script_and_mismatched_allowlist",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    steps:
      - name: Install govulncheck
        run: go install example.com/evil@latest
      - name: Sneaky step
        run: go test ./...
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
`,
			wantSubstrs: []string{
				"does not match expected allowlisted command",
				"runs inline script ('go test ./...') instead of './scripts/ci-local.ps1 -CI'",
			},
		},
		{
			name:     "negative_reusable_verify_caller_with_env_and_wrong_uses",
			fileName: "release.yaml",
			yaml: `---
name: Release
jobs:
  verify:
    uses: ./.github/workflows/other.yaml
    env:
      BAD: "1"
  custom-caller:
    uses: ./.github/workflows/ci.yaml
    working-directory: ./bad
    env:
      BAD: "2"
`,
			wantSubstrs: []string{
				"release.yaml: verify job 'verify' must either invoke './scripts/ci-local.ps1 -CI' or call './.github/workflows/ci.yaml'",
				"release.yaml: verify job 'verify' must not define job-level 'env:' override",
				"release.yaml: verify job 'custom-caller' must not define job-level 'working-directory:' ('./bad')",
				"release.yaml: verify job 'custom-caller' must not define job-level 'env:' override",
			},
		},
		{
			name:     "negative_malformed_defaults_and_non_scalar_run",
			fileName: "ci.yaml",
			yaml: `---
name: CI
defaults: "not-a-map"
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    steps:
      - name: Run CI
        run: [not, scalar]
`,
			wantSubstrs: []string{
				"job 'test-and-build' step 'Run CI' 'run:' must be a scalar string",
				"verify job 'test-and-build' defines steps but does not invoke './scripts/ci-local.ps1 -CI'",
				"workflow defines malformed 'defaults:'",
			},
		},
		{
			name:     "positive_defaults_run_shell_pwsh_allowed",
			fileName: "ci.yaml",
			yaml: `---
name: CI
defaults:
  run:
    shell: pwsh
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    defaults:
      run:
        shell: pwsh
    steps:
      - name: Run CI
        shell: pwsh
        run: ./scripts/ci-local.ps1 -CI
`,
		},
		{
			name:     "negative_canonical_step_shell_timeout_and_unsupported_keys",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    steps:
      - name: Run CI Echo
        shell: "echo {0}"
        timeout-minutes: 1
        with:
          ignored: true
        run: ./scripts/ci-local.ps1 -CI
      - name: Run CI Bash Wrapper
        shell: bash -c "true" {0}
        run: pwsh ./scripts/ci-local.ps1 -CI
`,
			wantSubstrs: []string{
				"ci.yaml: canonical CI step 'Run CI Echo' in job 'test-and-build' must not define 'shell:' override ('echo {0}') (only 'pwsh' is permitted)",
				"ci.yaml: canonical CI step 'Run CI Echo' in job 'test-and-build' must not define 'timeout-minutes:' ('1')",
				"ci.yaml: canonical CI step 'Run CI Echo' in job 'test-and-build' must not define execution-altering or unsupported key 'with:'",
				"ci.yaml: canonical CI step 'Run CI Bash Wrapper' in job 'test-and-build' must not define 'shell:' override ('bash -c \"true\" {0}') (only 'pwsh' is permitted)",
			},
		},
		{
			name:     "negative_defaults_run_shell_and_unsupported_keys",
			fileName: "ci.yaml",
			yaml: `---
name: CI
defaults:
  run:
    shell: "echo {0}"
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    defaults:
      custom: 1
      run:
        shell: bash
        extra: val
    steps:
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
`,
			wantSubstrs: []string{
				"ci.yaml: workflow must not define 'defaults.run.shell' ('echo {0}') on verify job(s) (test-and-build) (only 'pwsh' is permitted)",
				"ci.yaml: verify job 'test-and-build' must not define unsupported 'defaults.custom'",
				"ci.yaml: verify job 'test-and-build' must not define 'defaults.run.shell' ('bash') (only 'pwsh' is permitted)",
				"ci.yaml: verify job 'test-and-build' must not define 'defaults.run.extra'",
			},
		},
		{
			name:     "negative_custom_verify_job_if_continue_on_error_fail_fast_timeout",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  custom-ci:
    runs-on: ubuntu-latest
    if: false
    continue-on-error: true
    timeout-minutes: 1
    strategy:
      fail-fast: true
    steps:
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
  custom-caller:
    uses: ./.github/workflows/ci.yaml
    if: github.event_name == 'push'
    continue-on-error: true
    timeout-minutes: 2
    strategy:
      fail-fast: ${{ inputs.ff }}
  hybrid-verify:
    uses: ./.github/workflows/ci.yaml
    steps:
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
`,
			wantSubstrs: []string{
				"ci.yaml: verify job 'custom-ci' must not define job-level 'if:' conditional ('false')",
				"ci.yaml: verify job 'custom-ci' must not define job-level 'continue-on-error: true'",
				"ci.yaml: verify job 'custom-ci' must not define job-level 'timeout-minutes:' ('1')",
				"ci.yaml: verify job 'custom-ci' must not set 'strategy.fail-fast: true'",
				"ci.yaml: verify job 'custom-caller' must not define job-level 'if:' conditional",
				"ci.yaml: verify job 'custom-caller' must not define job-level 'continue-on-error: true'",
				"ci.yaml: verify job 'custom-caller' must not define job-level 'timeout-minutes:' ('2')",
				"ci.yaml: verify job 'custom-caller' must not set 'strategy.fail-fast' to dynamic or non-false value ('${{ inputs.ff }}')",
				"ci.yaml: verify job 'hybrid-verify' must not define both 'uses:' and 'steps:'",
			},
		},
		{
			name:     "positive_verify_job_matrix_os_allowlisted_runners",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  test-and-build:
    name: Test & Build (${{ matrix.os }})
    permissions:
      contents: read
    runs-on: ${{ matrix.os }}
    strategy:
      fail-fast: false
      matrix:
        os: [ubuntu-latest, windows-latest, macos-latest]
    steps:
      - name: Run CI
        shell: pwsh
        run: ./scripts/ci-local.ps1 -CI
`,
		},
		{
			name:     "negative_verify_job_container_services_and_unallowlisted_runs_on",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  test-and-build:
    runs-on: self-hosted
    container: golang:1.25
    services:
      db:
        image: postgres:16
    steps:
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
  custom-seq-runner:
    runs-on: [self-hosted, linux]
    steps:
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
  custom-expr-runner:
    runs-on: ${{ inputs.runner }}
    steps:
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
`,
			wantSubstrs: []string{
				"ci.yaml: verify job 'test-and-build' must not define execution-altering or unsupported key 'container:' to preserve single-source contract.",
				"ci.yaml: verify job 'test-and-build' must not define execution-altering or unsupported key 'services:' to preserve single-source contract.",
				"ci.yaml: verify job 'test-and-build' defines non-allowlisted 'runs-on:' ('self-hosted')",
				"ci.yaml: verify job 'custom-seq-runner' 'runs-on:' must be a scalar GitHub-hosted runner or '${{ matrix.os }}'",
				"ci.yaml: verify job 'custom-expr-runner' defines non-allowlisted 'runs-on:' ('${{ inputs.runner }}')",
			},
		},
		{
			name:     "negative_verify_job_matrix_os_rejects_unallowlisted_and_missing_matrix",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  test-and-build:
    runs-on: ${{ matrix.os }}
    strategy:
      fail-fast: false
      matrix:
        os: [ubuntu-latest, self-hosted]
        include:
          - os: custom-runner
    steps:
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
  missing-matrix:
    runs-on: ${{ matrix.os }}
    steps:
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
`,
			wantSubstrs: []string{
				"ci.yaml: verify job 'test-and-build' 'strategy.matrix.os' contains non-allowlisted runner 'self-hosted'.",
				"ci.yaml: verify job 'test-and-build' 'strategy.matrix.include' contains non-allowlisted 'os' runner 'custom-runner'.",
				"ci.yaml: verify job 'missing-matrix' uses '${{ matrix.os }}' without a 'strategy.matrix.os' allowlist.",
			},
		},
		{
			name:     "negative_verify_job_matrix_os_case_insensitive_keys_and_shadowing",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  test-and-build:
    runs-on: ${{ matrix.os }}
    strategy:
      fail-fast: false
      matrix:
        os: [ubuntu-latest]
        OS: [self-hosted]
        include:
          - OS: custom-runner
          - os: ubuntu-latest
            Os: another-self-hosted
    steps:
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
`,
			wantSubstrs: []string{
				"ci.yaml: verify job 'test-and-build' 'strategy.matrix.os' contains non-allowlisted runner 'self-hosted'.",
				"ci.yaml: verify job 'test-and-build' 'strategy.matrix.include' contains non-allowlisted 'os' runner 'custom-runner'.",
				"ci.yaml: verify job 'test-and-build' 'strategy.matrix.include' contains non-allowlisted 'os' runner 'another-self-hosted'.",
			},
		},
		{
			name:     "negative_canonical_ci_windows_backslash_path_fails_closed",
			fileName: `.github\workflows\CI.YAML`,
			yaml: `---
name: CI
jobs: {}
`,
			wantSubstrs: []string{
				`.github\workflows\CI.YAML: canonical CI workflow must define at least one verify job to preserve single-source contract.`,
			},
		},
		{
			name:     "negative_reusable_verify_caller_rejects_with_secrets_and_runs_on",
			fileName: "release.yaml",
			yaml: `---
name: Release
jobs:
  verify:
    uses: ./.github/workflows/ci.yaml
    runs-on: ubuntu-latest
    with:
      skip-tests: true
    secrets: inherit
`,
			wantSubstrs: []string{
				"release.yaml: reusable verify job 'verify' must not define 'runs-on:' ('ubuntu-latest') to preserve single-source contract.",
				"release.yaml: verify job 'verify' must not define execution-altering or unsupported key 'with:' to preserve single-source contract.",
				"release.yaml: verify job 'verify' must not define execution-altering or unsupported key 'secrets:' to preserve single-source contract.",
			},
		},
		{
			name:     "negative_canonical_ci_yaml_missing_jobs_fails_closed",
			fileName: "ci.yaml",
			yaml: `---
name: CI
on: [push]
`,
			wantSubstrs: []string{
				"ci.yaml: canonical CI workflow must define at least one verify job to preserve single-source contract.",
			},
		},
		{
			name:     "negative_canonical_ci_yaml_null_jobs_fails_closed",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
`,
			wantSubstrs: []string{
				"ci.yaml: canonical CI workflow must define at least one verify job to preserve single-source contract.",
			},
		},
		{
			name:     "negative_canonical_ci_yml_empty_jobs_fails_closed",
			fileName: "ci.yml",
			yaml: `---
name: CI
jobs: {}
`,
			wantSubstrs: []string{
				"ci.yml: canonical CI workflow must define at least one verify job to preserve single-source contract.",
			},
		},
		{
			name:     "negative_canonical_ci_yaml_non_verify_jobs_only_fails_closed",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  notify:
    runs-on: ubuntu-latest
    steps:
      - name: "Dispatch consolidated status card to #dev-ci-builds"
        run: echo "done"
`,
			wantSubstrs: []string{
				"ci.yaml: canonical CI workflow must define at least one verify job to preserve single-source contract.",
			},
		},
		{
			name:     "positive_auxiliary_workflow_missing_jobs_zero_violations",
			fileName: "auxiliary.yaml",
			yaml: `---
name: Auxiliary
on: workflow_dispatch
`,
		},
		{
			name:     "positive_auxiliary_workflow_null_jobs_zero_violations",
			fileName: "auxiliary.yaml",
			yaml: `---
name: Auxiliary
jobs: null
`,
		},
		{
			name:     "positive_auxiliary_workflow_empty_jobs_zero_violations",
			fileName: "auxiliary.yml",
			yaml: `---
name: Auxiliary
jobs: {}
`,
		},
		{
			name:     "negative_verify_job_scalar_strategy_with_matrix_os_fails_closed",
			fileName: "ci.yaml",
			yaml: `---
name: CI
jobs:
  test-and-build:
    runs-on: ${{ matrix.os }}
    strategy: ${{ fromJSON('{"matrix":{"os":["self-hosted"]}}') }}
    steps:
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
`,
			wantSubstrs: []string{
				"ci.yaml: verify job 'test-and-build' 'strategy' must be a YAML mapping.",
				"ci.yaml: verify job 'test-and-build' 'strategy' must be a YAML mapping when 'runs-on:' uses '${{ matrix.os }}'.",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := gate0.VerifyWorkflowYAML(tc.fileName, []byte(tc.yaml))
			if len(tc.wantSubstrs) == 0 {
				if len(got) != 0 {
					t.Fatalf("expected 0 violations, got: %v", got)
				}
				return
			}

			joined := strings.Join(got, "\n")
			for _, want := range tc.wantSubstrs {
				if !strings.Contains(joined, want) {
					t.Errorf("expected violations to contain %q\ngot:\n%s", want, joined)
				}
			}
		})
	}
}

func TestVerifyWorkflowsDir_DetectsViolationsAcrossFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ci.yaml"), []byte(`---
name: CI
env:
  GLOBAL_OVERRIDE: "1"
jobs:
  test-and-build:
    runs-on: ubuntu-latest
    steps:
      - name: Run CI
        run: ./scripts/ci-local.ps1 -CI
`), 0o644); err != nil {
		t.Fatal(err)
	}

	violations, err := gate0.VerifyWorkflowsDir(dir)
	if err != nil {
		t.Fatalf("VerifyWorkflowsDir error: %v", err)
	}
	if len(violations) != 1 || !strings.Contains(violations[0], "workflow must not define 'env:' override") {
		t.Fatalf("unexpected violations: %v", violations)
	}
}
