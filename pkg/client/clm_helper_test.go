package client

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

// TestGetClmNextToken_ComputesFromRequestNotResponse pins getClmNextToken's stop rules:
//
//  1. The next offset comes from the request, not the response's Offset, so a response
//     that doesn't echo it back can't stall the token.
//  2. A zero or absent Total doesn't end listing after page one.
//  3. A short page ends listing unless Next or a positive Total says there is more.
func TestGetClmNextToken_ComputesFromRequestNotResponse(t *testing.T) {
	tests := []struct {
		name         string
		requested    clmRequestedPage
		itemCount    int
		hasNext      bool
		total        int
		wantEmpty    bool
		wantNextOfft int
	}{
		{"advances on a full page", clmRequestedPage{Offset: 0, PageSize: 100}, 100, false, 250, false, 100},
		{"advances from a non-zero offset", clmRequestedPage{Offset: 100, PageSize: 100}, 100, false, 250, false, 200},
		{"terminates on a short last page confirmed by total", clmRequestedPage{Offset: 200, PageSize: 100}, 50, false, 250, true, 0},
		{"terminates when a full page reaches total exactly", clmRequestedPage{Offset: 200, PageSize: 100}, 100, false, 250, true, 0},
		{"terminates on an empty page even if total/hasNext say more remain", clmRequestedPage{Offset: 100, PageSize: 100}, 0, true, 250, true, 0},
		{"does not terminate early on a full page when total is zero/unreliable", clmRequestedPage{Offset: 0, PageSize: 100}, 100, false, 0, false, 100},
		{"terminates on a short page when neither total nor hasNext say otherwise (the common case)", clmRequestedPage{Offset: 200, PageSize: 100}, 50, false, 0, true, 0},
		{"does NOT terminate on a short page when hasNext explicitly says there's more", clmRequestedPage{Offset: 200, PageSize: 100}, 50, true, 0, false, 250},
		{"does NOT terminate on a short page when total explicitly says more remains", clmRequestedPage{Offset: 0, PageSize: 100}, 60, false, 250, false, 60},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := getClmNextToken(tt.requested, tt.itemCount, tt.hasNext, tt.total, "")
			if err != nil {
				t.Fatalf("getClmNextToken: %v", err)
			}
			if tt.wantEmpty {
				if got != "" {
					t.Fatalf("expected an empty (terminating) token, got %q", got)
				}
				return
			}
			if got == "" {
				t.Fatal("expected a non-empty continuation token, got empty")
			}
			decoded, err := decodeClmPageToken(got)
			if err != nil {
				t.Fatalf("decodeClmPageToken: %v", err)
			}
			if decoded.Offset != tt.wantNextOfft {
				t.Errorf("expected next offset %d, got %d", tt.wantNextOfft, decoded.Offset)
			}
		})
	}
}

// TestGetClmNextToken_ExactBoundaryDoesNotLoop documents that when Total is an exact
// multiple of the page size, a full page landing exactly on Total stops immediately —
// no need to wait for an empty page in this case, since Total confirms it.
func TestGetClmNextToken_ExactBoundaryDoesNotLoop(t *testing.T) {
	got, err := getClmNextToken(clmRequestedPage{Offset: 100, PageSize: 100}, 100, false, 200, "")
	if err != nil {
		t.Fatalf("getClmNextToken: %v", err)
	}
	if got != "" {
		t.Fatalf("expected termination when a full page lands exactly on total, got %q", got)
	}
}

// TestGetClmNextToken_CapsRunawayPagination pins maxClmListPages: with no Total, the cap fires from
// either the request count or the offset floor; with a known Total it never fires.
func TestGetClmNextToken_CapsRunawayPagination(t *testing.T) {
	t.Run("reaches the cap through normal advancement", func(t *testing.T) {
		requested := clmRequestedPage{Offset: (maxClmListPages - 1) * 100, PageSize: 100}
		_, err := getClmNextToken(requested, 100, false, 0, "")
		if err == nil {
			t.Fatal("expected an error once maxClmListPages is reached, got nil")
		}
	})

	t.Run("does not fire just below the cap", func(t *testing.T) {
		requested := clmRequestedPage{Offset: (maxClmListPages - 2) * 100, PageSize: 100}
		got, err := getClmNextToken(requested, 100, false, 0, "")
		if err != nil {
			t.Fatalf("expected no error just below the cap, got: %v", err)
		}
		if got == "" {
			t.Fatal("expected a continuation token just below the cap, got empty")
		}
	})

	t.Run("fires from a resumed request with no persisted page history", func(t *testing.T) {
		// Offset alone, with Requests at its zero value (as a pre-cap or
		// round-tripped token would decode to), must still trigger the cap.
		requested := clmRequestedPage{Offset: maxClmListPages * 100, PageSize: 100}
		_, err := getClmNextToken(requested, 100, false, 0, "")
		if err == nil {
			t.Fatal("expected the cap to fire from Offset alone, got nil error")
		}
	})

	t.Run("fires from a short-page runaway that the offset floor alone would miss", func(t *testing.T) {
		// itemCount (1) is far short of PageSize (100) but hasNext keeps forcing
		// continuation, so nextOffset only advances by 1 per request — the offset
		// floor (nextOffset/PageSize) would need PageSize times more requests than
		// requested.Requests to reach the same cap. Set Requests to exactly one below
		// the cap to isolate that it alone is what trips it here.
		requested := clmRequestedPage{Offset: maxClmListPages - 1, PageSize: 100, Requests: maxClmListPages - 1}
		_, err := getClmNextToken(requested, 1, true, 0, "")
		if err == nil {
			t.Fatal("expected the request-count estimate to trip the cap even though the offset floor would not have")
		}
	})

	t.Run("does not fire past the cap when Total is known, and ends at Total", func(t *testing.T) {
		total := (maxClmListPages + 5) * 100
		pastCap := clmRequestedPage{Offset: maxClmListPages * 100, PageSize: 100, Requests: maxClmListPages}
		got, err := getClmNextToken(pastCap, 100, false, total, "")
		if err != nil {
			t.Fatalf("expected no error past the cap with a known Total, got: %v", err)
		}
		if got == "" {
			t.Fatal("expected a continuation token past the cap with a known Total, got empty")
		}

		lastPage := clmRequestedPage{Offset: total - 100, PageSize: 100, Requests: maxClmListPages + 4}
		got, err = getClmNextToken(lastPage, 100, false, total, "")
		if err != nil {
			t.Fatalf("getClmNextToken: %v", err)
		}
		if got != "" {
			t.Fatalf("expected termination at Total, got %q", got)
		}
	})
}

// rawJSONFields builds a map[string]json.RawMessage from plain Go values, for
// constructing hand-built CLM account discovery responses in tests below.
func rawJSONFields(t *testing.T, fields map[string]any) map[string]json.RawMessage {
	t.Helper()
	out := make(map[string]json.RawMessage, len(fields))
	for k, v := range fields {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json.Marshal(%q): %v", k, err)
		}
		out[k] = b
	}
	return out
}

// An empty folder search page fails only while Total says folders remain past its offset.
func TestClmFolderSearchEndedEarly(t *testing.T) {
	tests := []struct {
		name      string
		offset    int
		itemCount int
		total     int
		wantErr   bool
	}{
		{"empty scope", 0, 0, 0, false},
		{"empty first page below total", 0, 0, 3, true},
		{"full last page", 0, 5, 5, false},
		{"empty page at total", 100, 0, 100, false},
		{"empty page past a total that shrank", 200, 0, 150, false},
		{"empty page below total", 100, 0, 101, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := clmFolderSearchEndedEarly(clmRequestedPage{Offset: tt.offset, PageSize: 100}, tt.itemCount, tt.total)
			if (err != nil) != tt.wantErr {
				t.Errorf("expected error %t, got %v", tt.wantErr, err)
			}
		})
	}
}

// A Total the page's Next link contradicts is lifted past the next offset, so the search keeps paging
// until the page cap past Total, where it errors; no Next, or no Total, leaves it alone.
func TestClmFolderSearchTotal(t *testing.T) {
	tests := []struct {
		name      string
		offset    int
		itemCount int
		hasNext   bool
		total     int
		want      int
		wantErr   bool
	}{
		{"next at a capped total", 900, 100, true, 1000, 1001, false},
		{"no next keeps total", 900, 100, false, 1000, 1000, false},
		{"next below total keeps total", 0, 100, true, 1000, 1000, false},
		{"next past total with a partial page", 1000, 50, true, 1000, 1051, false},
		{"next with no total stays 0", 0, 100, true, 0, 0, false},
		{"next just inside the page cap past total", 99900, 100, true, 100, 100001, false},
		{"next at the page cap past total errors", 100000, 100, true, 100, 0, true},
		{"empty scope", 0, 0, false, 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := clmFolderSearchTotal(clmRequestedPage{Offset: tt.offset, PageSize: 100}, tt.itemCount, tt.hasNext, tt.total)
			if (err != nil) != tt.wantErr {
				t.Fatalf("expected error %t, got %v", tt.wantErr, err)
			}
			if got != tt.want {
				t.Errorf("expected total %d, got %d", tt.want, got)
			}
		})
	}
}

// A search whose last page of a correct Total carries Next keeps paging, and ends there without it;
// one that keeps sending Next to the page cap past Total fails with its own error.
func TestClmFolderSearchTotal_FeedsGetClmNextToken(t *testing.T) {
	requested := clmRequestedPage{Offset: 99900, PageSize: 100}

	t.Run("next at a correct total continues", func(t *testing.T) {
		total, err := clmFolderSearchTotal(requested, 100, true, 100000)
		if err != nil {
			t.Fatalf("clmFolderSearchTotal: %v", err)
		}
		got, err := getClmNextToken(requested, 100, true, total, "")
		if err != nil {
			t.Fatalf("getClmNextToken: %v", err)
		}
		if got == "" {
			t.Fatal("expected a continuation token while CLM sends Next, got empty")
		}
	})

	t.Run("no next at a correct total ends", func(t *testing.T) {
		total, err := clmFolderSearchTotal(requested, 100, false, 100000)
		if err != nil {
			t.Fatalf("clmFolderSearchTotal: %v", err)
		}
		got, err := getClmNextToken(requested, 100, false, total, "")
		if err != nil {
			t.Fatalf("getClmNextToken: %v", err)
		}
		if got != "" {
			t.Fatalf("expected termination at Total, got %q", got)
		}
	})

	t.Run("next at the page cap past total fails", func(t *testing.T) {
		farPast := clmRequestedPage{Offset: 100000, PageSize: 100}
		_, err := clmFolderSearchTotal(farPast, 100, true, 100)
		if err == nil || !strings.Contains(err.Error(), "kept sending Next") {
			t.Fatalf("expected a kept-sending-Next error once the search pages maxClmListPages beyond Total, got %v", err)
		}
	})
}

// The CLM discovery response schema isn't documented, so the base URL is read from any recognized
// field name, and a response without one fails instead of resolving to an empty URL.
func TestClmExtractBaseURLField_FindsRecognizedFieldRegardlessOfShape(t *testing.T) {
	tests := []struct {
		name    string
		raw     map[string]any
		wantURL string
		wantOK  bool
	}{
		{
			"ApiBaseUrl (highest priority, matches CLM's legacy token response field)",
			map[string]any{ClmDiscoveryFieldAPIBaseURL: "https://api.na1.clm.docusign.net"},
			"https://api.na1.clm.docusign.net", true,
		},
		{"snake_case api_base_url", map[string]any{"api_base_url": "https://api.eu1.clm.docusign.net"}, "https://api.eu1.clm.docusign.net", true},
		{"ObjectApiUrl fallback", map[string]any{"ObjectApiUrl": "https://api.na2.clm.docusign.net"}, "https://api.na2.clm.docusign.net", true},
		{
			"prefers the first match when multiple candidates are present",
			map[string]any{ClmDiscoveryFieldAPIBaseURL: "https://first.example", "object_api_url": "https://second.example"},
			"https://first.example", true,
		},
		{"empty string value does not count as a match", map[string]any{ClmDiscoveryFieldAPIBaseURL: ""}, "", false},
		{"no recognized field at all", map[string]any{"SomeOtherField": "unrelated", "AccountId": "acct-123"}, "", false},
		{
			"generic BaseUrl/base_url are not recognized, to avoid matching an unrelated field",
			map[string]any{"BaseUrl": "https://maybe-unrelated.example", "base_url": "https://also-maybe-unrelated.example"},
			"", false,
		},
		{"empty response body", map[string]any{}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := clmExtractBaseURLField(rawJSONFields(t, tt.raw))
			if ok != tt.wantOK || got != tt.wantURL {
				t.Errorf("clmExtractBaseURLField(%+v) = (%q, %v), want (%q, %v)", tt.raw, got, ok, tt.wantURL, tt.wantOK)
			}
		})
	}
}

// TestValidateClmURL pins the domain-family check: an exact-host check
// against the discovered CLM base URL would hard-fail every Task API call the first
// time CLM legitimately serves a task href from a sibling host — this package's
// own confirmed base-URL-resolution flow already spans two unrelated domains
// (*.clm.docusign.net for the Object API, auth.springcm.com for discovery), so
// validateClmURL checks domain family instead of exact host equality.
func TestValidateClmURL(t *testing.T) {
	c := &Client{clmBaseURI: "https://api.na1.clm.docusign.net"}

	tests := []struct {
		name    string
		rawURL  string
		wantErr bool
	}{
		{"exact host match", "https://api.na1.clm.docusign.net/v2/acct/changesecuritytasks/1", false},
		{"sibling docusign.net host", "https://tasks.na2.clm.docusign.net/v2/acct/changesecuritytasks/1", false},
		{"springcm.com sibling (CLM's other confirmed domain)", "https://auth.springcm.com/v2/acct/changesecuritytasks/1", false},
		{"unrelated host", "https://attacker.example.com/v2/acct/changesecuritytasks/1", true},
		{"docusign.net as a suffix of an unrelated domain is not a match", "https://evil-docusign.net.attacker.com/x", true},
		{"scheme mismatch", "http://api.na1.clm.docusign.net/v2/acct/changesecuritytasks/1", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := url.Parse(tt.rawURL)
			if err != nil {
				t.Fatalf("url.Parse: %v", err)
			}
			err = c.validateClmURL(u, "test href")
			if (err != nil) != tt.wantErr {
				t.Errorf("validateClmURL(%q) error = %v, wantErr %v", tt.rawURL, err, tt.wantErr)
			}
		})
	}

	// A --base-url/mock target has no domain of its own to fall back on, so the exact
	// match must compare host+port, not just host: switching to Hostname() (which
	// strips the port) for that branch would let a same-host, different-port href
	// through.
	t.Run("exact-match branch rejects a same-host different-port href", func(t *testing.T) {
		mockClient := &Client{clmBaseURI: "http://127.0.0.1:5000"}
		u, err := url.Parse("http://127.0.0.1:9999/v2/acct/changesecuritytasks/1")
		if err != nil {
			t.Fatalf("url.Parse: %v", err)
		}
		if err := mockClient.validateClmURL(u, "test href"); err == nil {
			t.Fatal("expected a different port on a non-domain host to be rejected")
		}
	})
}
