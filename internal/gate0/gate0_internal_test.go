package gate0

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestKindGuards_DirectAST(t *testing.T) {
	t.Parallel()

	nonScalarKey := &yaml.Node{Kind: yaml.SequenceNode, Line: 4}
	jobMapping := &yaml.Node{
		Kind: yaml.MappingNode,
		Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Value: "runs-on"},
			{Kind: yaml.ScalarNode, Value: "ubuntu-latest"},
		},
	}
	root := &yaml.Node{
		Kind: yaml.MappingNode,
		Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Value: "jobs"},
			{
				Kind: yaml.MappingNode,
				Content: []*yaml.Node{
					nonScalarKey,
					jobMapping,
				},
			},
		},
	}

	violations := inspectWorkflowRoot("direct.yaml", root)
	if len(violations) != 1 || !strings.Contains(violations[0], "job key must be a scalar string") {
		t.Fatalf("expected non-scalar job key violation, got %v", violations)
	}

	if _, ok := mappingLookup(&yaml.Node{
		Kind: yaml.MappingNode,
		Content: []*yaml.Node{
			nonScalarKey,
			{Kind: yaml.ScalarNode, Value: "ignored"},
		},
	}, ""); ok {
		t.Fatalf("expected mappingLookup to ignore non-scalar keys")
	}
}

func TestExactStepAllowlist_VerifyJobsRequireExactRun(t *testing.T) {
	t.Parallel()

	if len(exactStepAllowlist) == 0 {
		t.Fatal("exactStepAllowlist must not be empty")
	}

	verifyEntries := 0
	for pairKey, rule := range exactStepAllowlist {
		jobID, stepName, ok := strings.Cut(pairKey, "/")
		if !ok || strings.TrimSpace(jobID) == "" || strings.TrimSpace(stepName) == "" {
			t.Fatalf("exactStepAllowlist key %q must follow \"jobID/stepName\" format", pairKey)
		}
		if namedVerifyJobs[jobID] {
			verifyEntries++
			if !rule.requireExactRun {
				t.Errorf("exactStepAllowlist entry %q targets verify job %q and must set requireExactRun: true", pairKey, jobID)
			}
			if strings.TrimSpace(rule.expectedRun) == "" {
				t.Errorf("exactStepAllowlist entry %q targets verify job %q and must specify a non-empty expectedRun", pairKey, jobID)
			}
		} else if rule.requireExactRun && strings.TrimSpace(rule.expectedRun) == "" {
			t.Errorf("exactStepAllowlist entry %q sets requireExactRun: true with an empty expectedRun", pairKey)
		}
	}

	if verifyEntries == 0 {
		t.Fatal("expected at least one verify-job entry in exactStepAllowlist")
	}
}
