package browser

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// The sitekey and its companions come from outside and end up in a script.
func TestTheValuesOfAWidgetStayValues(t *testing.T) {
	widget := &Widget{Sitekey: `0x1"}, alert(1), {"__API__</script>`, CData: `a"b`}
	script, err := showWidget(widget)
	if err != nil {
		t.Fatal(err)
	}
	_, call, found := strings.Cut(script, "})(")
	if !found {
		t.Fatalf("no call at the end of the script:\n%s", script)
	}
	var arguments []any
	call = strings.TrimSuffix(strings.TrimSpace(call), ")")
	if err := json.Unmarshal([]byte("["+call+"]"), &arguments); err != nil {
		t.Fatalf("%v in %s", err, call)
	}
	want := []any{map[string]any{"sitekey": widget.Sitekey, "cData": widget.CData}, turnstileAPI}
	if !reflect.DeepEqual(arguments, want) {
		t.Errorf("arguments %v, want %v", arguments, want)
	}
}

func TestWhatCannotBeHelpedEndsTheWaiting(t *testing.T) {
	for _, tc := range []struct {
		state widgetState
		want  string
	}{
		{widgetState{}, ""},
		{widgetState{Error: "300030", Errors: 1}, ""},
		{widgetState{Error: "300030", Errors: 3}, "the challenge failed"},
		{widgetState{Error: "110200", Errors: 1}, "the sitekey is not meant for this host"},
	} {
		if got := tc.state.failure(); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.state, got, tc.want)
		}
	}
}
