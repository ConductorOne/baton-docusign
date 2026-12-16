package client

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
)

// clmMaxPageSize is CLM's documented maximum limit: https://developers.docusign.com/docs/clm-api/clm101/object-api
const clmMaxPageSize = 100

// clmRequestedPage records what a paged CLM request actually asked for — offset and
// page size — so the response can be paginated against ground truth instead of trusting
// response fields that were never confirmed to be populated reliably (see
// getClmNextToken). Requests is how many requests this pagination sequence has made so
// far (0 for the first).
type clmRequestedPage struct {
	Offset   int
	PageSize int
	Requests int
}

// preparePagedRequestClm prepares a paged request URL using CLM's confirmed query
// param names (pageSortParams.offset/limit/...) — distinct from eSignature's
// start_position/count (see preparePagedRequest in helper.go). Returns what it
// requested alongside the URL, so callers can compute the next-page token from that
// rather than from the response (see getClmNextToken).
func preparePagedRequestClm(baseURL *url.URL, endpoint string, options PageOptions) (*url.URL, clmRequestedPage, error) {
	endpointURL, err := url.Parse(endpoint)
	if err != nil {
		return nil, clmRequestedPage{}, fmt.Errorf("invalid CLM endpoint: %w", err)
	}

	fullURL := baseURL.ResolveReference(endpointURL)
	query := fullURL.Query()

	offset := 0
	requests := 0
	if options.PageToken != "" {
		decoded, err := decodeClmPageToken(options.PageToken)
		if err != nil {
			return nil, clmRequestedPage{}, fmt.Errorf("invalid CLM page token: %w", err)
		}
		offset = decoded.Offset
		requests = decoded.Requests
	}
	query.Set("pageSortParams.offset", strconv.Itoa(offset))

	pageSize := options.PageSize
	if pageSize <= 0 || pageSize > clmMaxPageSize {
		pageSize = clmMaxPageSize
	}
	query.Set("pageSortParams.limit", strconv.Itoa(pageSize))

	fullURL.RawQuery = query.Encode()
	return fullURL, clmRequestedPage{Offset: offset, PageSize: pageSize, Requests: requests}, nil
}

// clmPageToken is the internal offset-based continuation token for CLM pagination.
// Requests counts how many requests this pagination sequence has made so far — see
// maxClmListPages. ResultHref is set only by SearchFolders: a search's results live at a
// per-task URL that CLM returns from the create call, so the token carries it forward.
type clmPageToken struct {
	Offset     int    `json:"offset"`
	Requests   int    `json:"requests"`
	ResultHref string `json:"resultHref,omitempty"`
}

func encodeClmPageToken(pt *clmPageToken) string {
	b, _ := json.Marshal(pt)
	return base64.StdEncoding.EncodeToString(b)
}

func decodeClmPageToken(token string) (*clmPageToken, error) {
	if token == "" {
		return &clmPageToken{Offset: 0}, nil
	}
	data, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		return nil, err
	}
	var pt clmPageToken
	if err := json.Unmarshal(data, &pt); err != nil {
		return nil, err
	}
	return &pt, nil
}

// maxClmListPages caps the pages of a list with no Total, and the pages a folder search may send
// Next past its Total, so a list that never ends fails the sync instead of paginating forever.
const maxClmListPages = 1000

// getClmNextToken returns the token for the next page, or "" when listing is done. It stops on
// an empty page, once the next offset reaches a positive Total, or on a short page with no Next
// link and no Total; otherwise it continues. With no Total, it errors when the page count (the
// larger of requests made and offset/PageSize) reaches maxClmListPages. resultHref goes into the
// token as is; only SearchFolders passes one.
func getClmNextToken(requested clmRequestedPage, itemCount int, hasNext bool, total int, resultHref string) (string, error) {
	if itemCount == 0 {
		return "", nil
	}
	nextOffset := requested.Offset + itemCount
	if total > 0 && nextOffset >= total {
		return "", nil
	}
	totalSaysMoreRemains := total > 0 && nextOffset < total
	if itemCount < requested.PageSize && !hasNext && !totalSaysMoreRemains {
		return "", nil
	}

	nextRequests := requested.Requests + 1
	pageEstimate := nextRequests
	if requested.PageSize > 0 {
		if floor := nextOffset / requested.PageSize; floor > pageEstimate {
			pageEstimate = floor
		}
	}
	if total <= 0 && pageEstimate >= maxClmListPages {
		return "", fmt.Errorf("exceeded %d pages paginating a CLM list — the API may be ignoring the requested offset", maxClmListPages)
	}

	return encodeClmPageToken(&clmPageToken{Offset: nextOffset, Requests: nextRequests, ResultHref: resultHref}), nil
}

// clmFolderSearchEndedEarly fails an empty search page short of Total: ending the scope there
// would drop the folders CLM never returned, and C1 would delete them.
func clmFolderSearchEndedEarly(requested clmRequestedPage, itemCount int, total int) error {
	if itemCount == 0 && total > requested.Offset {
		return fmt.Errorf("CLM folder search returned no folders at offset %d of Total %d", requested.Offset, total)
	}
	return nil
}

// clmFolderSearchTotal lifts a Total that CLM contradicts with a Next link, for up to maxClmListPages
// pages past it, then errors; a Total with no Next still ends the scope.
func clmFolderSearchTotal(requested clmRequestedPage, itemCount int, hasNext bool, total int) (int, error) {
	nextOffset := requested.Offset + itemCount
	if total <= 0 || !hasNext || nextOffset < total {
		return total, nil
	}
	if nextOffset-total >= maxClmListPages*requested.PageSize {
		return 0, fmt.Errorf("CLM folder search kept sending Next %d pages past Total %d", maxClmListPages, total)
	}
	return nextOffset + 1, nil
}
