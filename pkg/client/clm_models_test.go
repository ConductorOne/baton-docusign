package client

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestClmErrorResponse_Message parses CLM's error envelope in the shape a live CLM tenant
// returned it: {"Error":{"UserMessage":...,"DeveloperMessage":...,"ErrorCode":...}}.
func TestClmErrorResponse_Message(t *testing.T) {
	t.Run("parses a real CLM error envelope", func(t *testing.T) {
		body := `{"Error":{"HttpStatusCode":401,"UserMessage":"Access Denied","DeveloperMessage":"Access Denied","ErrorCode":103,"ReferenceId":"4c2e455a-9d5e-42c8-8328-cf25bfec684f"}}`
		var e ClmErrorResponse
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if want := "CLM API error 103: Access Denied [ReferenceId 4c2e455a-9d5e-42c8-8328-cf25bfec684f]"; e.Message() != want {
			t.Errorf("Message() = %q, want %q", e.Message(), want)
		}
	})

	t.Run("includes DeveloperMessage when it differs from UserMessage", func(t *testing.T) {
		body := `{"Error":{"UserMessage":"Access Denied","DeveloperMessage":"token missing impersonation scope","ErrorCode":103}}`
		var e ClmErrorResponse
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if want := "CLM API error 103: Access Denied (token missing impersonation scope)"; e.Message() != want {
			t.Errorf("Message() = %q, want %q", e.Message(), want)
		}
	})

	t.Run("appends DeveloperMessage before ReferenceId", func(t *testing.T) {
		body := `{"Error":{"UserMessage":"Access Denied","DeveloperMessage":"token missing impersonation scope","ErrorCode":103,"ReferenceId":"ref-1"}}`
		var e ClmErrorResponse
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if want := "CLM API error 103: Access Denied (token missing impersonation scope) [ReferenceId ref-1]"; e.Message() != want {
			t.Errorf("Message() = %q, want %q", e.Message(), want)
		}
	})

	t.Run("falls back to a generic message when the body is empty", func(t *testing.T) {
		var e ClmErrorResponse
		if want := "unknown CLM API error"; e.Message() != want {
			t.Errorf("Message() = %q, want %q", e.Message(), want)
		}
	})

	t.Run("uses DeveloperMessage as the primary text when UserMessage is empty", func(t *testing.T) {
		body := `{"Error":{"DeveloperMessage":"token missing impersonation scope","ErrorCode":103}}`
		var e ClmErrorResponse
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if want := "CLM API error 103: token missing impersonation scope"; e.Message() != want {
			t.Errorf("Message() = %q, want %q", e.Message(), want)
		}
	})
}

// TestClmUserSecurityEntry_UnmarshalJSON pins both wire shapes: decoding a flat
// {Href,...} entry as nested would leave Href "" silently, and the full-state round trip
// in Grant/Revoke would then drop every other user's folder access.
func TestClmUserSecurityEntry_UnmarshalJSON(t *testing.T) {
	t.Run("nested Item shape (Groups' confirmed shape)", func(t *testing.T) {
		body := `{"Item":{"Href":"https://clm.example.com/v2/acct/members/1","Email":"a@example.com"},"AccessType":"View"}`
		var e ClmUserSecurityEntry
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if e.Href != "https://clm.example.com/v2/acct/members/1" || e.AccessType != "View" {
			t.Errorf("got %+v", e)
		}
	})

	t.Run("flat shape falls back instead of leaving Href empty", func(t *testing.T) {
		body := `{"Href":"https://clm.example.com/v2/acct/members/1","Email":"a@example.com","AccessType":"View"}`
		var e ClmUserSecurityEntry
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if e.Href != "https://clm.example.com/v2/acct/members/1" {
			t.Errorf("expected the flat shape's Href to be picked up, got %+v", e)
		}
		if e.AccessType != "View" {
			t.Errorf("got %+v", e)
		}
	})

	for _, tt := range []struct {
		name string
		body string
	}{
		{"Item is null", `{"Item":null,"AccessType":"View"}`},
		{"Item is an empty object", `{"Item":{},"AccessType":"View"}`},
		{"member nested under an unrecognized key", `{"Member":{"Href":"https://clm.example.com/v2/acct/members/1"},"AccessType":"View"}`},
	} {
		t.Run("fails loud instead of silently blanking Href: "+tt.name, func(t *testing.T) {
			var e ClmUserSecurityEntry
			if err := json.Unmarshal([]byte(tt.body), &e); err == nil {
				t.Fatalf("expected an error for an unrecognized wire shape, got %+v", e)
			}
		})
	}

	t.Run("error does not leak PII field values", func(t *testing.T) {
		body := `{"Member":{"Href":"https://clm.example.com/v2/acct/members/1","Email":"secret@example.com","FirstName":"Alice","LastName":"Smith"},"AccessType":"View"}`
		var e ClmUserSecurityEntry
		err := json.Unmarshal([]byte(body), &e)
		if err == nil {
			t.Fatalf("expected an error for an unrecognized wire shape, got %+v", e)
		}
		for _, leaked := range []string{"secret@example.com", "Alice", "Smith"} {
			if strings.Contains(err.Error(), leaked) {
				t.Errorf("error message leaked PII field value %q: %v", leaked, err)
			}
		}
	})
}

// TestClmGroupSecurityEntry_UnmarshalJSON mirrors ClmUserSecurityEntry's fail-loud
// guard and flat-shape fallback: Groups' nested shape is confirmed live today, but if
// that ever regresses, an empty-Href entry silently round-tripped into a
// PatchFolderSecurity body would drop that group's real folder access under replace
// semantics.
func TestClmGroupSecurityEntry_UnmarshalJSON(t *testing.T) {
	t.Run("flat shape falls back instead of hard-failing", func(t *testing.T) {
		body := `{"Href":"https://clm.example.com/v2/acct/groups/1","Name":"Legal","AccessType":"View"}`
		var e ClmGroupSecurityEntry
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if e.Href != "https://clm.example.com/v2/acct/groups/1" || e.Name != "Legal" {
			t.Errorf("got %+v", e)
		}
	})

	t.Run("fails loud on an unrecognized shape without leaking field values", func(t *testing.T) {
		body := `{"Item":{},"AccessType":"View","Name":"Legal"}`
		var e ClmGroupSecurityEntry
		err := json.Unmarshal([]byte(body), &e)
		if err == nil {
			t.Fatalf("expected an error for an unrecognized wire shape, got %+v", e)
		}
		if strings.Contains(err.Error(), "Legal") {
			t.Errorf("error message leaked a field value: %v", err)
		}
	})
}

// TestClmRoleSecurityEntry_UnmarshalJSON: Roles' Item is confirmed live only as a flat
// string; if CLM ever nests it like Groups, decoding must not fail every clm_folder read,
// Grant and Revoke on that folder.
func TestClmRoleSecurityEntry_UnmarshalJSON(t *testing.T) {
	t.Run("flat string shape (confirmed live)", func(t *testing.T) {
		body := `{"AccessType":"View","Item":"FullSubscriber"}`
		var e ClmRoleSecurityEntry
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if e.Item != "FullSubscriber" || e.AccessType != "View" {
			t.Errorf("got %+v", e)
		}
	})

	t.Run("nested object shape doesn't hard-fail", func(t *testing.T) {
		body := `{"AccessType":"View","Item":{"Name":"FullSubscriber","Href":"https://clm.example.com/v2/acct/roles/1"}}`
		var e ClmRoleSecurityEntry
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if e.Item != "FullSubscriber" || e.AccessType != "View" {
			t.Errorf("got %+v", e)
		}
	})
}

func TestIsClmNoWorkflowTaskGroupsError(t *testing.T) {
	notFound := status.Error(codes.NotFound, "Request failed with status 404")
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"404 with ErrorCode 104", &ClmAPIError{ErrorCode: 104, err: notFound}, true},
		{"404 with ErrorCode 104, wrapped", fmt.Errorf("baton-docusign: outer: %w", &ClmAPIError{ErrorCode: 104, err: notFound}), true},
		{"404 with another ErrorCode", &ClmAPIError{ErrorCode: 103, err: notFound}, false},
		{"404 without ErrorCode", notFound, false},
		{"403 with ErrorCode 104", &ClmAPIError{ErrorCode: 104, err: status.Error(codes.PermissionDenied, "denied")}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsClmNoWorkflowTaskGroupsError(tt.err); got != tt.want {
				t.Errorf("IsClmNoWorkflowTaskGroupsError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestClmAPIError_PreservesMessageAndCode(t *testing.T) {
	inner := status.Error(codes.NotFound, "Request failed with status 404: CLM API error 104: x")
	err := &ClmAPIError{ErrorCode: 104, err: inner}
	if err.Error() != inner.Error() {
		t.Errorf("expected Error() to equal the wrapped error's message, got %q", err.Error())
	}
	if status.Code(err) != codes.NotFound {
		t.Errorf("expected status.Code to see through ClmAPIError, got %s", status.Code(err))
	}
}
