package api

import "testing"

func TestStatusForCodeRoundTrip(t *testing.T) {
	for _, code := range []string{CodeInvalid, CodeUnauthorized, CodeForbidden, CodeNotFound,
		CodeConflict, CodeBudget, CodeClosed, CodeProtocol, CodeInternal} {
		want := code
		if code == CodeBudget || code == CodeClosed {
			want = CodeConflict // told apart by the body, not the status
		}
		if got := codeForStatus(StatusForCode(code)); got != want {
			t.Errorf("%s: status %d maps back to %s", code, StatusForCode(code), got)
		}
	}
}
