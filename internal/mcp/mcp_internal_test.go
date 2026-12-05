package mcp

import (
	"reflect"
	"strings"
	"testing"

	"github.com/kidthales/resumai/internal/domain"
)

func structJSONTagSet(t *testing.T, typ reflect.Type, omit ...string) map[string]struct{} {
	t.Helper()
	omitted := make(map[string]bool, len(omit))
	for _, k := range omit {
		omitted[k] = true
	}
	tags := make(map[string]struct{}, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		rawTag := f.Tag.Get("json")
		name := strings.Split(rawTag, ",")[0]
		if name == "" || name == "-" || omitted[name] {
			continue
		}
		tags[name] = struct{}{}
	}
	return tags
}

func assertJSONTagParity(t *testing.T, label string, mcpType, domainType reflect.Type, omitMCP ...string) {
	t.Helper()
	got := structJSONTagSet(t, mcpType, omitMCP...)
	want := structJSONTagSet(t, domainType)

	for k := range want {
		if _, ok := got[k]; !ok {
			t.Errorf("%s: domain JSON tag %q missing from MCP input struct %s", label, k, mcpType.Name())
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s: MCP input struct %s has extra JSON tag %q not present on domain %s", label, mcpType.Name(), k, domainType.Name())
		}
	}
}

func TestRecordAuditsDomainJSONTagParity(t *testing.T) {
	assertJSONTagParity(
		t,
		"AuditBundle",
		reflect.TypeOf(recordAuditsInput{}),
		reflect.TypeOf(domain.AuditBundle{}),
		"application_id",
	)
	assertJSONTagParity(
		t,
		"FactCheckReport",
		reflect.TypeOf(recordAuditsFactCheckInput{}),
		reflect.TypeOf(domain.FactCheckReport{}),
	)
	assertJSONTagParity(
		t,
		"AlignmentCheckReport",
		reflect.TypeOf(recordAuditsAlignmentCheckInput{}),
		reflect.TypeOf(domain.AlignmentCheckReport{}),
	)
	assertJSONTagParity(
		t,
		"FactualDiscrepancy",
		reflect.TypeOf(recordAuditsDiscrepancyInput{}),
		reflect.TypeOf(domain.FactualDiscrepancy{}),
	)
}
