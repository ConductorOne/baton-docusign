package connector

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/conductorone/baton-docusign/pkg/client"
	"github.com/conductorone/baton-docusign/pkg/client/clmtest"
	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
	"github.com/conductorone/baton-sdk/pkg/pagination"
	"github.com/conductorone/baton-sdk/pkg/session"
	rs "github.com/conductorone/baton-sdk/pkg/types/resource"
	"github.com/conductorone/baton-sdk/pkg/types/sessions"
	"github.com/grpc-ecosystem/go-grpc-middleware/logging/zap/ctxzap"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// --- Pure-function tests: clmSlugForAccessType / clmAccessTypeForSlug ---
//
// These map the CLM API's AccessType enum onto the 5 static entitlement slugs.
// Getting this wrong silently mis-grants or drops access in a security review, so
// it's covered directly rather than only through the higher-level Grants()/Grant()
// tests below.

func TestClmSlugForAccessType(t *testing.T) {
	tests := []struct {
		accessType string
		wantSlug   string
		wantOK     bool
	}{
		{client.ClmAccessTypeView, "view", true},
		{client.ClmAccessTypeViewCreate, "view_create", true},
		{client.ClmAccessTypeViewEdit, "view_edit", true},
		{client.ClmAccessTypeViewEditDelete, "view_edit_delete", true},
		{client.ClmAccessTypeViewEditDeleteSetAccess, "view_edit_delete_set_access", true},
		{client.ClmAccessTypeNoAccess, "", false},
		{client.ClmAccessTypeInherit, "", false},
		{client.ClmAccessTypeCustom, "", false},
		{"", "", false},
	}
	for _, tt := range tests {
		slug, ok := clmSlugForAccessType(tt.accessType)
		if ok != tt.wantOK || slug != tt.wantSlug {
			t.Errorf("clmSlugForAccessType(%q) = (%q, %v), want (%q, %v)", tt.accessType, slug, ok, tt.wantSlug, tt.wantOK)
		}
	}
}

func TestClmAccessTypeForSlug_RoundTrips(t *testing.T) {
	for _, fe := range clmFolderEntitlements {
		got, ok := clmAccessTypeForSlug(fe.slug)
		if !ok || got != fe.accessType {
			t.Errorf("clmAccessTypeForSlug(%q) = (%q, %v), want (%q, true)", fe.slug, got, ok, fe.accessType)
		}
	}
	if _, ok := clmAccessTypeForSlug("not_a_real_slug"); ok {
		t.Error("expected clmAccessTypeForSlug to reject an unknown slug")
	}
}

// --- Integration tests against the clmtest mock server ---

func TestClmFolderBuilder_List_FailsWhenClmUnavailable(t *testing.T) {
	// See clm_members_test.go's identical test for the full rationale.
	s, _ := clmtest.NewServer(t)
	badClient := s.NewClientWithToken("wrong-token")
	b := newClmFolderBuilder(badClient, true, nil)
	ctx := context.Background()

	resources, _, err := b.List(ctx, nil, rs.SyncOpAttrs{PageToken: pagination.Token{Size: 10}})
	if err == nil {
		t.Fatal("expected List to fail when CLM is unavailable, got nil error")
	}
	if len(resources) != 0 {
		t.Errorf("expected zero resources on a hard failure, got %d", len(resources))
	}
}

func TestClmFolderBuilder_List(t *testing.T) {
	_, clmClient := clmtest.NewServer(t)
	folderBuilder := newClmFolderBuilder(clmClient, true, nil)
	ctx := context.Background()
	store := newFakeSessionStore()

	roots, syncResults, err := folderBuilder.List(ctx, nil, rs.SyncOpAttrs{PageToken: pagination.Token{Size: 1}})
	if err != nil {
		t.Fatalf("List(nil): %v", err)
	}
	if len(roots) != 1 || roots[0].Id.Resource != "folder-root" || roots[0].ParentResourceId != nil || syncResults.NextPageToken != "" {
		t.Fatalf("expected the unparented call to return only the root folder without a parent or next page, got %v (next %q)", roots, syncResults.NextPageToken)
	}

	var children []*v2.Resource
	pageToken := ""
	for i := 0; i < 10; i++ {
		resources, syncResults, err := folderBuilder.List(ctx, roots[0].Id, rs.SyncOpAttrs{PageToken: pagination.Token{Size: 1, Token: pageToken}, Session: store})
		if err != nil {
			t.Fatalf("List page %d: %v", i, err)
		}
		children = append(children, resources...)
		if syncResults.NextPageToken == "" {
			break
		}
		pageToken = syncResults.NextPageToken
	}

	if len(children) != 2 {
		t.Fatalf("expected 2 CLM folders under the root (templates, contracts), got %d", len(children))
	}
	for _, child := range children {
		if child.ParentResourceId.GetResource() != "folder-root" {
			t.Errorf("folder %s: expected parent folder-root, got %v", child.Id.Resource, child.ParentResourceId)
		}
	}
}

// A 404 on a later page of subfolders fails the sync, ErrorCode 104 included.
func TestClmFolderBuilder_List_LaterPageNotFoundFailsSync(t *testing.T) {
	for _, errorCode := range []int{103, 104} {
		t.Run(strconv.Itoa(errorCode), func(t *testing.T) {
			srv, clmClient := clmtest.NewServer(t)
			srv.SeedFolderTree()
			folderBuilder := newClmFolderBuilder(clmClient, true, nil)
			agreementsID := &v2.ResourceId{ResourceType: clmFolderResourceType.Id, Resource: "folder-agreements"}

			_, firstPage, err := folderBuilder.List(context.Background(), agreementsID, rs.SyncOpAttrs{Session: newFakeSessionStore()})
			if err != nil || firstPage.NextPageToken == "" {
				t.Fatalf("expected a first page with a next page token, got token %q (err: %v)", firstPage.NextPageToken, err)
			}

			srv.ForceListChildFoldersError("folder-agreements", http.StatusNotFound, errorCode)
			_, _, err = folderBuilder.List(context.Background(), agreementsID, rs.SyncOpAttrs{PageToken: pagination.Token{Token: firstPage.NextPageToken}})
			if status.Code(err) != codes.PermissionDenied {
				t.Fatalf("expected PermissionDenied for a later page 404 with ErrorCode %d, got %v", errorCode, err)
			}
		})
	}
}

func TestClmFolderBuilder_List_SystemFolderNotFoundFailsSync(t *testing.T) {
	srv, clmClient := clmtest.NewServer(t)
	srv.ForceSystemFolderError("home", http.StatusNotFound, 104)
	folderBuilder := newClmFolderBuilder(clmClient, true, nil)

	_, _, err := folderBuilder.List(context.Background(), nil, rs.SyncOpAttrs{})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for a system folder 404 other than ErrorCode 108, got %v", err)
	}
}

func TestClmFolderBuilder_List_EmitsSystemFoldersWithTheirParents(t *testing.T) {
	srv, clmClient := clmtest.NewServer(t)
	srv.SeedFolderTree()
	folderBuilder := newClmFolderBuilder(clmClient, true, nil)

	topLevelFolders, _, err := folderBuilder.List(context.Background(), nil, rs.SyncOpAttrs{})
	if err != nil {
		t.Fatalf("List(nil): %v", err)
	}

	gotParents := map[string]string{}
	for _, folderResource := range topLevelFolders {
		gotParents[folderResource.Id.Resource] = folderResource.GetParentResourceId().GetResource()
	}
	wantParents := map[string]string{
		"folder-root":          "",
		"folder-home":          "",
		"folder-other-sources": "folder-root",
		"folder-salesforce":    "folder-other-sources",
	}
	if !maps.Equal(gotParents, wantParents) {
		t.Errorf("top-level folders and parents = %v, want %v", gotParents, wantParents)
	}
}

// TestClmFolderBuilder_List_WalksWholeFolderTree walks a wide and deep folder tree, plus a
// Home tree outside the root.
func TestClmFolderBuilder_List_WalksWholeFolderTree(t *testing.T) {
	srv, clmClient := clmtest.NewServer(t)
	srv.SeedFolderTree()

	assertClmFolderWalkReachesWholeTree(t, srv, newClmFolderBuilder(clmClient, true, nil))
}

// assertClmFolderWalkReachesWholeTree drives List the way the SDK does: one unparented call,
// then one parented call per folder however often it is emitted, and compares the emitted
// folders and their parents with the mock's tree.
func assertClmFolderWalkReachesWholeTree(t *testing.T, srv *clmtest.Server, folderBuilder *clmFolderBuilder) {
	t.Helper()
	ctx := context.Background()

	store := newFakeSessionStore()
	gotParents := map[string]string{}
	pendingParents := []*v2.ResourceId{nil}
	for len(pendingParents) > 0 {
		parentID := pendingParents[0]
		pendingParents = pendingParents[1:]

		pageToken := ""
		for {
			resources, syncResults, err := folderBuilder.List(ctx, parentID, rs.SyncOpAttrs{PageToken: pagination.Token{Token: pageToken}, Session: store})
			if err != nil {
				t.Fatalf("List(parent=%v): %v", parentID, err)
			}

			for _, folderResource := range resources {
				folderID := folderResource.Id.Resource
				parentFolderID := folderResource.GetParentResourceId().GetResource()
				if seenParentID, seen := gotParents[folderID]; seen {
					if seenParentID != parentFolderID {
						t.Fatalf("folder %s emitted with parent %q and with parent %q", folderID, seenParentID, parentFolderID)
					}
					continue
				}
				gotParents[folderID] = parentFolderID

				var child v2.ChildResourceType
				folderAnnos := annotations.Annotations(folderResource.Annotations)
				hasChild, err := folderAnnos.Pick(&child)
				if err != nil {
					t.Fatalf("folder %s: Pick(ChildResourceType): %v", folderID, err)
				}
				if hasChild && child.ResourceTypeId == clmFolderResourceType.Id {
					pendingParents = append(pendingParents, folderResource.Id)
				}
			}

			if syncResults == nil || syncResults.NextPageToken == "" {
				break
			}
			pageToken = syncResults.NextPageToken
		}
	}

	wantParents := srv.FolderParents()
	if len(gotParents) != len(wantParents) {
		t.Fatalf("walk emitted %d folders, want %d", len(gotParents), len(wantParents))
	}

	for folderID, wantParent := range wantParents {
		if gotParents[folderID] != wantParent {
			t.Errorf("folder %s: parent %q, want %q", folderID, gotParents[folderID], wantParent)
		}
	}
}

// The first page of a folder's subfolders also stores the folder's security for Grants, even when it is empty.
func TestClmFolderBuilder_List_StoresParentSecurityForGrants(t *testing.T) {
	srv, clmClient := clmtest.NewServer(t)
	folderBuilder := newClmFolderBuilder(clmClient, true, nil)
	ctx := context.Background()
	store := newFakeSessionStore()

	for _, folderID := range []string{"folder-contracts", "folder-templates"} {
		parentID := &v2.ResourceId{ResourceType: clmFolderResourceType.Id, Resource: folderID}
		if _, _, err := folderBuilder.List(ctx, parentID, rs.SyncOpAttrs{Session: store}); err != nil {
			t.Fatalf("List(parent=%s): %v", folderID, err)
		}
	}

	if got, want := store.keysWithPrefix(clmFolderSecuritySessionPrefix), []string{"folder-contracts", "folder-templates"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("expected the security of %v in the session store, got %v", want, got)
	}
	stored, err := session.GetManyJSON[client.ClmFolderSecurity](ctx, store, []string{"folder-contracts", "folder-templates"}, sessions.WithPrefix(clmFolderSecuritySessionPrefix))
	if err != nil {
		t.Fatalf("GetManyJSON: %v", err)
	}
	if want := srv.FolderSecurity("folder-contracts"); !reflect.DeepEqual(stored["folder-contracts"], want) {
		t.Errorf("stored security of folder-contracts = %+v, want %+v", stored["folder-contracts"], want)
	}
	templatesSecurity := stored["folder-templates"]
	if len(templatesSecurity.Groups) != 0 || len(templatesSecurity.Roles) != 0 || len(templatesSecurity.Users) != 0 {
		t.Errorf("expected an empty stored security for folder-templates, got %+v", templatesSecurity)
	}
}

// A folder costs one folder read however many pages of subfolders it has: an incomplete embedded page is ignored and the child folders list starts from its first page.
func TestClmFolderBuilder_List_ReadsAndStoresFolderOnce(t *testing.T) {
	srv, clmClient := clmtest.NewServer(t)
	srv.SeedFolderTree() // folder-agreements has 150 direct children
	folderBuilder := newClmFolderBuilder(clmClient, true, nil)
	store := newFakeSessionStore()
	agreementsID := &v2.ResourceId{ResourceType: clmFolderResourceType.Id, Resource: "folder-agreements"}

	var gotIDs []string
	pageToken := ""
	for pages := 0; pages < 10; pages++ { // safety bound for the test loop itself
		resources, syncResults, err := folderBuilder.List(context.Background(), agreementsID, rs.SyncOpAttrs{PageToken: pagination.Token{Token: pageToken}, Session: store})
		if err != nil {
			t.Fatalf("List page %d: %v", pages, err)
		}
		for _, folderResource := range resources {
			gotIDs = append(gotIDs, folderResource.Id.Resource)
			if folderResource.ParentResourceId.GetResource() != "folder-agreements" {
				t.Errorf("folder %s: expected parent folder-agreements, got %v", folderResource.Id.Resource, folderResource.ParentResourceId)
			}
		}
		if syncResults.NextPageToken == "" {
			break
		}
		pageToken = syncResults.NextPageToken
	}

	if len(gotIDs) != 150 {
		t.Fatalf("expected 150 subfolders, got %d", len(gotIDs))
	}
	for i, folderID := range gotIDs {
		if want := fmt.Sprintf("folder-agreements-%03d", i+1); folderID != want {
			t.Fatalf("subfolder %d: expected %s, got %s", i, want, folderID)
		}
	}
	if queries := srv.FolderReadQueries(); len(queries) != 1 {
		t.Errorf("expected one folder read for all pages, got %d: %v", len(queries), queries)
	}
	if requests := srv.ChildFolderRequestCount(); requests != 2 {
		t.Errorf("expected two child folder pages (100 and 50 subfolders), got %d requests", requests)
	}
	if store.setManyCalls != 1 {
		t.Errorf("expected the security stored once, got %d writes", store.setManyCalls)
	}
}

// listAllClmSubfolderIDs drives List for one folder from its first page to the last and returns the emitted folder IDs.
func listAllClmSubfolderIDs(t *testing.T, folderBuilder *clmFolderBuilder, folderID string) []string {
	t.Helper()

	parentID := &v2.ResourceId{ResourceType: clmFolderResourceType.Id, Resource: folderID}
	store := newFakeSessionStore()
	var gotIDs []string
	pageToken := ""
	for pages := 0; pages < 10; pages++ { // safety bound for the test loop itself
		resources, syncResults, err := folderBuilder.List(context.Background(), parentID, rs.SyncOpAttrs{PageToken: pagination.Token{Token: pageToken}, Session: store})
		if err != nil {
			t.Fatalf("List(parent=%s) page %d: %v", folderID, pages, err)
		}
		for _, folderResource := range resources {
			gotIDs = append(gotIDs, folderResource.Id.Resource)
		}
		if syncResults.NextPageToken == "" {
			return gotIDs
		}
		pageToken = syncResults.NextPageToken
	}
	t.Fatalf("List(parent=%s) did not finish within 10 pages", folderID)
	return nil
}

// A complete embedded page of subfolders is emitted as is: one folder read, no child folders call, no next page.
func TestClmFolderBuilder_List_CompleteEmbeddedPageMakesNoChildFoldersCall(t *testing.T) {
	tests := []struct {
		name         string
		folderID     string
		wantChildren int
	}{
		{"leaf", "folder-templates", 0},
		{"fewer subfolders than a page", "folder-company", 10},
		{"exactly one page of subfolders", "folder-salesforce", 20},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			srv, clmClient := clmtest.NewServer(t)
			srv.SeedFolderTree()

			gotIDs := listAllClmSubfolderIDs(t, newClmFolderBuilder(clmClient, true, nil), testCase.folderID)
			if len(gotIDs) != testCase.wantChildren {
				t.Errorf("expected %d subfolders, got %d", testCase.wantChildren, len(gotIDs))
			}
			if queries := srv.FolderReadQueries(); len(queries) != 1 {
				t.Errorf("expected one folder read, got %v", queries)
			}
			if requests := srv.ChildFolderRequestCount(); requests != 0 {
				t.Errorf("expected no child folders call, got %d", requests)
			}
		})
	}
}

// An embedded page that doesn't prove it is complete is dropped and the child folders list starts from its first page, so every subfolder is emitted once.
func TestClmFolderBuilder_List_IncompleteEmbeddedPageListsFromFirstPage(t *testing.T) {
	tests := []struct {
		name         string
		folderID     string
		omit         clmtest.ExpandedFoldersOmit
		wantChildren int
	}{
		{"more subfolders than a page", "folder-agreements", clmtest.ExpandedFoldersOmitNothing, 150},
		{"Total omitted", "folder-company", clmtest.ExpandedFoldersOmitTotal, 10},
		{"Folders omitted", "folder-company", clmtest.ExpandedFoldersOmitCollection, 10},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			srv, clmClient := clmtest.NewServer(t)
			srv.SeedFolderTree()
			srv.SetExpandedFoldersOmit(testCase.omit)

			gotIDs := listAllClmSubfolderIDs(t, newClmFolderBuilder(clmClient, true, nil), testCase.folderID)
			if len(gotIDs) != testCase.wantChildren {
				t.Fatalf("expected %d subfolders, got %d", testCase.wantChildren, len(gotIDs))
			}
			seen := map[string]bool{}
			for _, folderID := range gotIDs {
				if seen[folderID] {
					t.Errorf("folder %s emitted more than once", folderID)
				}
				seen[folderID] = true
			}
			if queries := srv.FolderReadQueries(); len(queries) != 1 {
				t.Errorf("expected one folder read, got %v", queries)
			}
			if requests := srv.ChildFolderRequestCount(); requests == 0 {
				t.Error("expected the child folders list to be called")
			}
		})
	}
}

func TestClmFolderBuilder_List_ReturnsSessionStoreError(t *testing.T) {
	_, clmClient := clmtest.NewServer(t)
	store := newFakeSessionStore()
	store.setManyErr = errors.New("session store unavailable")

	parentID := &v2.ResourceId{ResourceType: clmFolderResourceType.Id, Resource: "folder-contracts"}
	_, _, err := newClmFolderBuilder(clmClient, true, nil).List(context.Background(), parentID, rs.SyncOpAttrs{Session: store})
	if !errors.Is(err, store.setManyErr) {
		t.Fatalf("expected the session store error to propagate, got %v", err)
	}
}

// A 404 on List's first page fails the sync, since CLM answers 404 both for a missing folder and for one the caller can't see.
func TestClmFolderBuilder_List_FirstPageNotFoundFailsSync(t *testing.T) {
	tests := []struct {
		name     string
		folderID string
		setup    func(srv *clmtest.Server)
	}{
		{
			name:     "missing folder",
			folderID: "folder-gone",
		},
		{
			name:     "folder the caller can't see",
			folderID: "folder-contracts",
			setup:    func(srv *clmtest.Server) { srv.SetFolderExpandedReadNotFound("folder-contracts") },
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			srv, clmClient := clmtest.NewServer(t)
			if testCase.setup != nil {
				testCase.setup(srv)
			}
			store := newFakeSessionStore()

			parentID := &v2.ResourceId{ResourceType: clmFolderResourceType.Id, Resource: testCase.folderID}
			_, _, err := newClmFolderBuilder(clmClient, true, nil).List(context.Background(), parentID, rs.SyncOpAttrs{Session: store})
			if status.Code(err) != codes.PermissionDenied {
				t.Fatalf("expected PermissionDenied, got %s (err: %v)", status.Code(err), err)
			}
			if queries := srv.FolderReadQueries(); len(queries) != 1 || queries[0] == "" {
				t.Errorf("expected one expanded folder read, got %v", queries)
			}
			if requests := srv.ChildFolderRequestCount(); requests != 0 {
				t.Errorf("expected no child folders call, got %d", requests)
			}
			if stored := store.keysWithPrefix(clmFolderSecuritySessionPrefix); len(stored) != 0 {
				t.Errorf("expected no stored security after a failed List, got %v", stored)
			}
		})
	}
}

// With configured folder IDs, List returns only those folders and stores their security for Grants.
func TestClmFolderBuilder_List_ConfiguredFolders(t *testing.T) {
	srv, clmClient := clmtest.NewServer(t)
	srv.ForceSystemFolderError("home", http.StatusInternalServerError, 0)
	configuredIDs := []string{"folder-contracts", "folder-templates"}
	// Unsorted and repeated on purpose: each folder is still read once.
	folderBuilder := newClmFolderBuilder(clmClient, true, []string{"folder-templates", "folder-contracts", " folder-templates"})
	ctx := context.Background()
	store := newFakeSessionStore()

	var resources []*v2.Resource
	pageToken := ""
	for pageIndex := range configuredIDs {
		page, syncResults, err := folderBuilder.List(ctx, nil, rs.SyncOpAttrs{Session: store, PageToken: pagination.Token{Token: pageToken}})
		if err != nil {
			t.Fatalf("List page %d: %v", pageIndex, err)
		}
		if len(page) != 1 {
			t.Fatalf("expected one folder on page %d, got %d", pageIndex, len(page))
		}
		resources = append(resources, page...)
		pageToken = syncResults.NextPageToken
		if isLastPage := pageIndex == len(configuredIDs)-1; isLastPage != (pageToken == "") {
			t.Fatalf("unexpected next page token %q on page %d", pageToken, pageIndex)
		}
	}
	var gotIDs []string
	for _, resource := range resources {
		gotIDs = append(gotIDs, resource.Id.Resource)
		if resource.ParentResourceId != nil {
			t.Errorf("expected %s to have no parent, got %v", resource.Id.Resource, resource.ParentResourceId)
		}
		resourceAnnos := annotations.Annotations(resource.Annotations)
		if resourceAnnos.Contains(&v2.ChildResourceType{}) {
			t.Errorf("expected %s to have no ChildResourceType annotation", resource.Id.Resource)
		}
	}
	if !reflect.DeepEqual(gotIDs, configuredIDs) {
		t.Errorf("expected folders %v, got %v", configuredIDs, gotIDs)
	}
	if queries := srv.FolderReadQueries(); len(queries) != len(configuredIDs) {
		t.Errorf("expected one read per configured folder, got %v", queries)
	}

	grants, _, err := folderBuilder.Grants(ctx, resources[0], rs.SyncOpAttrs{Session: store})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}
	if len(grants) == 0 {
		t.Error("expected grants from the stored security, got none")
	}
	if queries := srv.FolderReadQueries(); len(queries) != len(configuredIDs) {
		t.Errorf("expected Grants to make no folder read, got %v", queries)
	}
}

func TestClmFolderBuilder_List_ConfiguredFolderNotFoundFailsSync(t *testing.T) {
	_, clmClient := clmtest.NewServer(t)
	folderBuilder := newClmFolderBuilder(clmClient, true, []string{"folder-contracts", "folder-gone"})

	pageAttrs := rs.SyncOpAttrs{Session: newFakeSessionStore(), PageToken: pagination.Token{Token: "folder-contracts"}}
	resources, _, err := folderBuilder.List(context.Background(), nil, pageAttrs)
	if status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "folder-gone") {
		t.Fatalf("expected PermissionDenied naming folder-gone, got %s (err: %v)", status.Code(err), err)
	}
	if len(resources) != 0 {
		t.Errorf("expected no resources, got %d", len(resources))
	}
}

// A 404 reading a folder's security in Grants fails the sync, since CLM answers 404 both for a missing folder and for one the caller can't see.
func TestClmFolderBuilder_Grants_SecurityNotFoundFailsSync(t *testing.T) {
	tests := []struct {
		name     string
		folderID string
		setup    func(srv *clmtest.Server)
	}{
		{
			name:     "missing folder",
			folderID: "folder-gone",
		},
		{
			name:     "folder the caller can't see",
			folderID: "folder-contracts",
			setup:    func(srv *clmtest.Server) { srv.SetFolderExpandedReadNotFound("folder-contracts") },
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			srv, clmClient := clmtest.NewServer(t)
			if testCase.setup != nil {
				testCase.setup(srv)
			}

			folderResource, err := rs.NewResource(testCase.folderID, clmFolderResourceType, testCase.folderID)
			if err != nil {
				t.Fatalf("NewResource: %v", err)
			}
			grants, _, err := newClmFolderBuilder(clmClient, true, nil).Grants(context.Background(), folderResource, rs.SyncOpAttrs{Session: newFakeSessionStore()})
			if status.Code(err) != codes.PermissionDenied {
				t.Fatalf("expected PermissionDenied, got %s (err: %v)", status.Code(err), err)
			}
			if len(grants) != 0 {
				t.Errorf("expected no grants, got %d", len(grants))
			}
			if queries := srv.FolderReadQueries(); len(queries) != 1 || queries[0] == "" {
				t.Errorf("expected one security read, got %v", queries)
			}
		})
	}
}

func TestClmFolderBuilder_StaticEntitlements(t *testing.T) {
	_, c := clmtest.NewServer(t)
	b := newClmFolderBuilder(c, true, nil)
	ctx := context.Background()

	ents, _, err := b.StaticEntitlements(ctx, rs.SyncOpAttrs{})
	if err != nil {
		t.Fatalf("StaticEntitlements: %v", err)
	}
	if len(ents) != 5 {
		t.Fatalf("expected exactly 5 static entitlements (the grantable tiers), got %d", len(ents))
	}
	for _, e := range ents {
		if len(e.GrantableTo) != 3 {
			t.Errorf("entitlement %q: expected grantable to clm_member/clm_group/clm_role (3 types), got %d", e.Slug, len(e.GrantableTo))
		}
	}

	// Entitlements() must return nil — the SDK doesn't call it when
	// StaticEntitlementSyncerV2 is implemented, but confirm it degrades safely anyway.
	if ents2, _, err := b.Entitlements(ctx, nil, rs.SyncOpAttrs{}); err != nil || ents2 != nil {
		t.Errorf("Entitlements() should return (nil, nil, nil), got (%v, _, %v)", ents2, err)
	}
}

func TestClmFolderBuilder_Grants_MapsAndSkipsCorrectly(t *testing.T) {
	// folder-contracts is seeded with 9 Security entries across all 3 principal-type
	// collections (see seed.go): a known-tier group, a "Custom" (unmapped) group, six
	// roles (five synced as clm_role, one not), and a known-tier member. Grants() must
	// emit exactly 7 grants, skipping the Custom entry rather than approximating it and
	// skipping the role clm_role does not sync.
	_, c := clmtest.NewServer(t)
	b := newClmFolderBuilder(c, true, nil)
	ctx := context.Background()

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	grants, _, err := b.Grants(ctx, folderResource, rs.SyncOpAttrs{Session: storeWithSyncedClmRoles(t, c)})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}
	if len(grants) != 7 {
		t.Fatalf("expected 7 grants (the Custom group entry and the UnheldRole entry should be skipped), got %d", len(grants))
	}

	var sawGroup, sawMember bool
	for _, g := range grants {
		switch g.Principal.Id.ResourceType {
		case clmGroupResourceType.Id:
			sawGroup = true
			if g.Principal.Id.Resource != "group-legal" {
				t.Errorf("expected the group grant to target group-legal, got %s", g.Principal.Id.Resource)
			}
			if len(g.Annotations) == 0 {
				t.Error("expected a GrantExpandable annotation on the group-principal grant")
			}
		case clmMemberResourceType.Id:
			sawMember = true
			if g.Principal.Id.Resource != "member-bob" {
				t.Errorf("expected the member grant to target member-bob, got %s", g.Principal.Id.Resource)
			}
		}
	}
	if !sawGroup || !sawMember {
		t.Errorf("expected a grant each for group/member principals; got group=%v member=%v", sawGroup, sawMember)
	}
}

// TestClmFolderBuilder_Grants_RoleGrants resolves roles against a real clm_role List: a
// shipped role (UserAdministrator has no holder) or one a member holds. UnheldRole is neither.
func TestClmFolderBuilder_Grants_RoleGrants(t *testing.T) {
	_, c := clmtest.NewServer(t)
	store := storeWithSyncedClmRoles(t, c)

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	grants, _, err := newClmFolderBuilder(c, true, nil).Grants(context.Background(), folderResource, rs.SyncOpAttrs{Session: store})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}

	roleGrants := map[string]string{}
	for _, folderGrant := range grants {
		if folderGrant.Principal.Id.ResourceType != clmRoleResourceType.Id {
			continue
		}
		role := folderGrant.Principal.Id.Resource
		roleGrants[role] = folderGrant.Entitlement.Id

		expandable := &v2.GrantExpandable{}
		grantAnnos := annotations.Annotations(folderGrant.Annotations)
		if ok, err := grantAnnos.Pick(expandable); err != nil || !ok {
			t.Fatalf("role %s: expected a GrantExpandable annotation (err: %v)", role, err)
		}
		if want := []string{"clm_role:" + role + ":" + clmRoleAssignedTag}; !reflect.DeepEqual(expandable.EntitlementIds, want) {
			t.Errorf("role %s: expected expandable entitlements %v, got %v", role, want, expandable.EntitlementIds)
		}
	}
	wantRoleGrants := map[string]string{
		"FullSubscriber":    "clm_folder:folder-contracts:view",
		"CLMAdmin":          "clm_folder:folder-contracts:view_edit",
		"CLMUser":           "clm_folder:folder-contracts:view",
		"UserAdministrator": "clm_folder:folder-contracts:view",
		"ContractReviewer":  "clm_folder:folder-contracts:view",
	}
	if !reflect.DeepEqual(roleGrants, wantRoleGrants) {
		t.Errorf("expected role grants %v, got %v", wantRoleGrants, roleGrants)
	}
	if store.getManyCalls != 2 {
		t.Errorf("expected two session reads per folder (its security and its roles), got %d", store.getManyCalls)
	}
}

func TestClmFolderBuilder_Grants_SkipsRolesWhenClmRoleIsNotSynced(t *testing.T) {
	_, c := clmtest.NewServer(t)
	store := newFakeSessionStore()

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	grants, _, err := newClmFolderBuilder(c, false, nil).Grants(context.Background(), folderResource, rs.SyncOpAttrs{Session: store})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}
	if len(grants) != 2 {
		t.Errorf("expected only the group and member grants, got %d: %+v", len(grants), grants)
	}
	if store.getManyCalls != 1 {
		t.Errorf("expected only the folder security session read, got %d reads", store.getManyCalls)
	}
}

// A clm_role List that recorded nothing (a sync resumed from an older version's checkpoint)
// must still yield the shipped roles' grants.
func TestClmFolderBuilder_Grants_ShippedRolesWithoutStoredRoles(t *testing.T) {
	_, c := clmtest.NewServer(t)

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	grants, _, err := newClmFolderBuilder(c, true, nil).Grants(context.Background(), folderResource, rs.SyncOpAttrs{Session: newFakeSessionStore()})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}

	var roles []string
	for _, folderGrant := range grants {
		if folderGrant.Principal.Id.ResourceType == clmRoleResourceType.Id {
			roles = append(roles, folderGrant.Principal.Id.Resource)
		}
	}
	if want := []string{"FullSubscriber", "UserAdministrator"}; !reflect.DeepEqual(roles, want) {
		t.Errorf("expected grants for the shipped roles %v, got %v", want, roles)
	}
}

func TestClmFolderBuilder_Grants_PropagatesSecuritySessionReadError(t *testing.T) {
	_, c := clmtest.NewServer(t)
	b := newClmFolderBuilder(c, true, nil)
	store := newFakeSessionStore()
	store.getManyErr = errors.New("session store unavailable")

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	if _, _, err := b.Grants(context.Background(), folderResource, rs.SyncOpAttrs{Session: store}); !errors.Is(err, store.getManyErr) {
		t.Fatalf("expected the session read error to propagate, got %v", err)
	}
}

func TestClmFolderBuilder_Grants_PropagatesRoleSessionReadError(t *testing.T) {
	_, c := clmtest.NewServer(t)
	b := newClmFolderBuilder(c, true, nil)
	store := newFakeSessionStore()
	store.getManyErr = errors.New("session store unavailable")
	store.getManyErrFromCall = 2

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	if _, _, err := b.Grants(context.Background(), folderResource, rs.SyncOpAttrs{Session: store}); !errors.Is(err, store.getManyErr) {
		t.Fatalf("expected the role session read error to propagate, got %v", err)
	}
}

func TestClmFolderBuilder_Grants_ShippedRolesSkipSessionRead(t *testing.T) {
	_, c := clmtest.NewServer(t)
	ctx := context.Background()

	if _, err := c.PatchFolderSecurity(ctx, "folder-templates", client.ClmFolderSecurityWrite{
		Roles: []client.ClmRoleSecurityEntry{{AccessType: client.ClmAccessTypeView, Item: "FullSubscriber"}},
	}); err != nil {
		t.Fatalf("PatchFolderSecurity (seed): %v", err)
	}
	store := newFakeSessionStore()

	folderResource, err := rs.NewResource("Templates", clmFolderResourceType, "folder-templates")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	grants, _, err := newClmFolderBuilder(c, true, nil).Grants(ctx, folderResource, rs.SyncOpAttrs{Session: store})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}
	if len(grants) != 1 || grants[0].Principal.Id.Resource != "FullSubscriber" {
		t.Errorf("expected only the FullSubscriber grant, got %+v", grants)
	}
	if store.getManyCalls != 1 {
		t.Errorf("expected only the folder security session read, got %d reads", store.getManyCalls)
	}
}

// TestClmFolderBuilder_Grants_SkipsRoleNotSyncedAsClmRole is a regression test: a Roles
// security entry referencing a role clm_role never synced (neither shipped nor held by a
// member) has no synced principal to grant against, so Grants() must skip it rather
// than blindly trust entry.Item.
func TestClmFolderBuilder_Grants_SkipsRoleNotSyncedAsClmRole(t *testing.T) {
	_, c := clmtest.NewServer(t)
	ctx := context.Background()

	if _, err := c.PatchFolderSecurity(ctx, "folder-templates", client.ClmFolderSecurityWrite{
		Roles: []client.ClmRoleSecurityEntry{{AccessType: client.ClmAccessTypeView, Item: "NotARealRole"}},
	}); err != nil {
		t.Fatalf("PatchFolderSecurity (seed): %v", err)
	}

	b := newClmFolderBuilder(c, true, nil)
	folderResource, err := rs.NewResource("Templates", clmFolderResourceType, "folder-templates")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	grants, _, err := b.Grants(ctx, folderResource, rs.SyncOpAttrs{Session: storeWithSyncedClmRoles(t, c)})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}
	if len(grants) != 0 {
		t.Errorf("expected the unsynced role entry to be skipped, got %d grants: %+v", len(grants), grants)
	}
}

// List stores the folder's security, so Grants makes no folder read.
func TestClmFolderBuilder_Grants_UsesStoredSecurityWithoutFolderRead(t *testing.T) {
	srv, c := clmtest.NewServer(t)
	store := storeWithSyncedClmRoles(t, c)
	folderBuilder := newClmFolderBuilder(c, true, nil)
	ctx := context.Background()

	contractsID := &v2.ResourceId{ResourceType: clmFolderResourceType.Id, Resource: "folder-contracts"}
	if _, _, err := folderBuilder.List(ctx, contractsID, rs.SyncOpAttrs{Session: store}); err != nil {
		t.Fatalf("List: %v", err)
	}
	readsAfterList := len(srv.FolderReadQueries())

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}
	grants, _, err := folderBuilder.Grants(ctx, folderResource, rs.SyncOpAttrs{Session: store})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}
	if len(grants) != 7 {
		t.Errorf("expected the 7 grants of folder-contracts, got %d", len(grants))
	}
	if reads := len(srv.FolderReadQueries()); reads != readsAfterList {
		t.Errorf("expected Grants to make no folder read, it made %d", reads-readsAfterList)
	}
}

// A folder whose List read returned no security, or a release change mid-sync, leaves no stored security.
func TestClmFolderBuilder_Grants_ReadsSecurityWhenNotStored(t *testing.T) {
	srv, c := clmtest.NewServer(t)

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}
	grants, _, err := newClmFolderBuilder(c, true, nil).Grants(context.Background(), folderResource, rs.SyncOpAttrs{Session: storeWithSyncedClmRoles(t, c)})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}
	if len(grants) != 7 {
		t.Errorf("expected the 7 grants of folder-contracts, got %d", len(grants))
	}
	if queries := srv.FolderReadQueries(); !reflect.DeepEqual(queries, []string{"expand=Security"}) {
		t.Errorf("expected one folder read expanding Security, got %v", queries)
	}
}

// A folder read without Security stores nothing, so Grants reads the security fresh and emits the folder's grants.
func TestClmFolderBuilder_List_SecurityOmittedIsReadByGrants(t *testing.T) {
	srv, c := clmtest.NewServer(t)
	store := storeWithSyncedClmRoles(t, c)
	folderBuilder := newClmFolderBuilder(c, true, nil)
	ctx := context.Background()

	srv.SetFolderSecurityOmitted("folder-contracts", true)
	contractsID := &v2.ResourceId{ResourceType: clmFolderResourceType.Id, Resource: "folder-contracts"}
	if _, _, err := folderBuilder.List(ctx, contractsID, rs.SyncOpAttrs{Session: store}); err != nil {
		t.Fatalf("List: %v", err)
	}
	if stored := store.keysWithPrefix(clmFolderSecuritySessionPrefix); len(stored) != 0 {
		t.Fatalf("expected no stored security for a read without Security, got %v", stored)
	}
	srv.SetFolderSecurityOmitted("folder-contracts", false)
	readsAfterList := len(srv.FolderReadQueries())

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}
	grants, _, err := folderBuilder.Grants(ctx, folderResource, rs.SyncOpAttrs{Session: store})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}
	if len(grants) != 7 {
		t.Errorf("expected the 7 grants of folder-contracts, got %d", len(grants))
	}
	if queries := srv.FolderReadQueries()[readsAfterList:]; !reflect.DeepEqual(queries, []string{"expand=Security"}) {
		t.Errorf("expected one folder read expanding Security, got %v", queries)
	}
}

// A Grants read that comes back without Security means no explicit entries: no grants and no error.
func TestClmFolderBuilder_Grants_EmitsNothingWhenSecurityIsOmitted(t *testing.T) {
	srv, c := clmtest.NewServer(t)
	srv.SetFolderSecurityOmitted("folder-contracts", true)

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}
	grants, _, err := newClmFolderBuilder(c, true, nil).Grants(context.Background(), folderResource, rs.SyncOpAttrs{Session: newFakeSessionStore()})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}
	if len(grants) != 0 {
		t.Errorf("expected no grants for a read without Security, got %d: %+v", len(grants), grants)
	}
}

func TestClmIsBenignUnmappedAccessType(t *testing.T) {
	tests := []struct {
		accessType string
		want       bool
	}{
		{client.ClmAccessTypeNoAccess, true},
		// Custom is deliberately excluded — it's a real, active grant this connector
		// can't round-trip, so logSkippedFolderSecurityEntry gives it its own distinct
		// Debug log instead of silencing it like the truly-inert values here.
		{client.ClmAccessTypeCustom, false},
		{client.ClmAccessTypeInherit, true},
		{client.ClmAccessTypeView, false},
		{"SomethingUnrecognized", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := clmIsBenignUnmappedAccessType(tt.accessType); got != tt.want {
			t.Errorf("clmIsBenignUnmappedAccessType(%q) = %v, want %v", tt.accessType, got, tt.want)
		}
	}
}

// TestClmFolderBuilder_Grants_LogsOnlyForGenuinelyUnrecognizedAccessType tests the
// observable behavior Grants() ships, not just the clmIsBenignUnmappedAccessType
// predicate in isolation: a genuinely unrecognized AccessType must still log (at
// Debug), while a benign one (NoAccess here) must stay silent even at Debug.
func TestClmFolderBuilder_Grants_LogsOnlyForGenuinelyUnrecognizedAccessType(t *testing.T) {
	_, c := clmtest.NewServer(t)
	ctx := context.Background()

	// Seeds all three principal-type collections, not just Groups: that's what makes the
	// principal_kind-to-distinguishing-field binding assertion below meaningful, rather
	// than only ever exercising the Groups branch.
	if _, err := c.PatchFolderSecurity(ctx, "folder-templates", client.ClmFolderSecurityWrite{
		Groups: []client.ClmGroupSecurityEntry{
			{AccessType: "SomethingUnrecognized", Href: "https://example.com/groups/group-x"},
			{AccessType: client.ClmAccessTypeNoAccess, Href: "https://example.com/groups/group-y"},
		},
		Roles: []client.ClmRoleSecurityEntry{
			{AccessType: "SomethingUnrecognized", Item: "FullSubscriber"},
			{AccessType: client.ClmAccessTypeNoAccess, Item: "Guest"},
		},
		Users: []client.ClmUserSecurityEntry{
			{AccessType: "SomethingUnrecognized", Href: "https://example.com/members/member-x"},
			{AccessType: client.ClmAccessTypeNoAccess, Href: "https://example.com/members/member-y"},
		},
	}); err != nil {
		t.Fatalf("PatchFolderSecurity (seed): %v", err)
	}

	core, logs := observer.New(zapcore.DebugLevel)
	observedCtx := ctxzap.ToContext(ctx, zap.New(core))

	b := newClmFolderBuilder(c, true, nil)
	folderResource, err := rs.NewResource("Templates", clmFolderResourceType, "folder-templates")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	grants, _, err := b.Grants(observedCtx, folderResource, rs.SyncOpAttrs{Session: newFakeSessionStore()})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}
	if len(grants) != 0 {
		t.Fatalf("expected all 6 entries to be skipped (none map to a grantable tier), got %d grants: %+v", len(grants), grants)
	}

	// Scoped to the access_type field so this only counts the three skip-log lines
	// Grants() emits, not any unrelated log traffic from the HTTP/cache layer
	// underneath GetFolder.
	entries := logs.FilterFieldKey("access_type").All()
	if len(entries) != 3 {
		t.Fatalf("expected exactly 3 log entries (one per Groups/Roles/Users branch, for the genuinely unrecognized AccessType only), got %d: %+v", len(entries), entries)
	}
	// The three branches share one constant message (no per-kind fmt.Sprintf — see
	// logSkippedFolderSecurityEntry's doc) and instead distinguish themselves via a
	// principal_kind field. Binding principal_kind to its distinguishing field (not just
	// checking each field appears SOMEWHERE across the 3 entries) catches a copy-paste
	// slip that swaps them between branches, e.g. the Users loop emitting group_href
	// under principal_kind "user".
	const wantMessage = "baton-docusign: skipping CLM folder security entry with an unmapped AccessType"
	wantFieldForKind := map[string]string{
		clmFolderPrincipalKindGroup: "group_href",
		clmFolderPrincipalKindRole:  "role",
		clmFolderPrincipalKindUser:  "member_href",
	}
	seenKind := map[string]bool{}
	for _, e := range entries {
		if e.Level != zapcore.DebugLevel {
			t.Errorf("expected the unmapped-AccessType log to be at Debug, got %v", e.Level)
		}
		if e.Message != wantMessage {
			t.Errorf("expected message %q, got %q", wantMessage, e.Message)
		}
		// Pins WHICH entry logged, not just how many: an inverted clmIsBenignUnmappedAccessType
		// check (silencing SomethingUnrecognized and logging NoAccess instead) would still
		// produce exactly 3 Debug entries, passing the assertions above on the exact bug this
		// test exists to catch.
		fields := e.ContextMap()
		if got := fields["access_type"]; got != "SomethingUnrecognized" {
			t.Errorf("expected the logged entry's access_type to be %q, got %q", "SomethingUnrecognized", got)
		}
		kind, _ := fields["principal_kind"].(string)
		wantField, ok := wantFieldForKind[kind]
		if !ok {
			t.Errorf("unexpected principal_kind %q", kind)
			continue
		}
		seenKind[kind] = true
		if _, ok := fields[wantField]; !ok {
			t.Errorf("expected principal_kind %q to carry the %q field, got fields %v", kind, wantField, fields)
		}
	}
	for kind := range wantFieldForKind {
		if !seenKind[kind] {
			t.Errorf("expected one log entry with principal_kind %q (the branch that never fired)", kind)
		}
	}
}

// TestClmFolderBuilder_Grants_LogsDistinctlyForCustomAccessType confirms Custom gets its
// own distinct Debug line, not silence like NoAccess/InheritFromParentFolder: unlike
// those two, Custom represents a real, active grant this connector can't round-trip to
// a single tier, so silencing it the same way would hide an actual access-visibility
// gap rather than just an expected inert state.
func TestClmFolderBuilder_Grants_LogsDistinctlyForCustomAccessType(t *testing.T) {
	_, c := clmtest.NewServer(t)
	ctx := context.Background()

	if _, err := c.PatchFolderSecurity(ctx, "folder-templates", client.ClmFolderSecurityWrite{
		Groups: []client.ClmGroupSecurityEntry{
			{AccessType: client.ClmAccessTypeCustom, Href: "https://example.com/groups/group-x"},
			{AccessType: client.ClmAccessTypeNoAccess, Href: "https://example.com/groups/group-y"},
		},
	}); err != nil {
		t.Fatalf("PatchFolderSecurity (seed): %v", err)
	}

	core, logs := observer.New(zapcore.DebugLevel)
	observedCtx := ctxzap.ToContext(ctx, zap.New(core))

	b := newClmFolderBuilder(c, true, nil)
	folderResource, err := rs.NewResource("Templates", clmFolderResourceType, "folder-templates")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	grants, _, err := b.Grants(observedCtx, folderResource, rs.SyncOpAttrs{Session: newFakeSessionStore()})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}
	if len(grants) != 0 {
		t.Fatalf("expected both entries to be skipped, got %d grants: %+v", len(grants), grants)
	}

	// Scoped to access_type-carrying entries only, like the sibling test above, so
	// unrelated log traffic from the HTTP/cache layer underneath GetFolder can't leak
	// into the count.
	entries := logs.FilterFieldKey("access_type").All()
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 log entry (Custom; NoAccess should stay silent), got %d: %+v", len(entries), entries)
	}
	if entries[0].Level != zapcore.DebugLevel {
		t.Errorf("expected the Custom-AccessType log to be at Debug, got %v", entries[0].Level)
	}
	if !strings.Contains(entries[0].Message, "Custom") {
		t.Errorf("expected the log message to distinctly mention Custom, got %q", entries[0].Message)
	}
	if got := entries[0].ContextMap()["access_type"]; got != client.ClmAccessTypeCustom {
		t.Errorf("expected access_type field to be %q, got %q", client.ClmAccessTypeCustom, got)
	}
}

func TestClmFolderBuilder_GrantAndRevoke_Idempotent(t *testing.T) {
	srv, c := clmtest.NewServer(t)
	b := newClmFolderBuilder(c, true, nil)
	ctx := context.Background()

	// folder-templates starts with no Security entries.
	folderResource, err := rs.NewResource("Templates", clmFolderResourceType, "folder-templates")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}
	groupResource, err := parseIntoClmGroupResource(&client.ClmGroup{Name: "Operations", Href: srv.GroupHref("group-ops")})
	if err != nil {
		t.Fatalf("parseIntoClmGroupResource: %v", err)
	}

	ent := &v2.Entitlement{Slug: "view_edit", Resource: folderResource}

	// Grant once: should succeed and actually write the entry.
	if _, annos, err := b.Grant(ctx, groupResource, ent); err != nil {
		t.Fatalf("Grant: %v", err)
	} else if hasAlreadyExists(annos) {
		t.Error("first Grant should not report GrantAlreadyExists")
	}
	groups := srv.FolderSecurity("folder-templates").Groups
	if len(groups) != 1 || groups[0].AccessType != client.ClmAccessTypeViewEdit {
		t.Fatalf("expected one ViewEdit group entry after Grant, got %+v", groups)
	}

	// Grant again: idempotent, should report GrantAlreadyExists and not duplicate.
	if _, annos, err := b.Grant(ctx, groupResource, ent); err != nil {
		t.Fatalf("second Grant: %v", err)
	} else if !hasAlreadyExists(annos) {
		t.Error("repeat Grant should report GrantAlreadyExists")
	}
	if groups := srv.FolderSecurity("folder-templates").Groups; len(groups) != 1 {
		t.Fatalf("expected still exactly one entry after a repeat Grant, got %d", len(groups))
	}

	// Revoke: should set AccessType to NoAccess (not remove the entry).
	grantObj := &v2.Grant{Principal: groupResource, Entitlement: ent}
	if annos, err := b.Revoke(ctx, grantObj); err != nil {
		t.Fatalf("Revoke: %v", err)
	} else if hasAlreadyRevoked(annos) {
		t.Error("first Revoke should not report GrantAlreadyRevoked")
	}
	groups = srv.FolderSecurity("folder-templates").Groups
	if len(groups) != 1 || groups[0].AccessType != client.ClmAccessTypeNoAccess {
		t.Fatalf("expected the entry's AccessType to become NoAccess after Revoke, got %+v", groups)
	}

	// Revoke again: idempotent.
	if annos, err := b.Revoke(ctx, grantObj); err != nil {
		t.Fatalf("second Revoke: %v", err)
	} else if !hasAlreadyRevoked(annos) {
		t.Error("repeat Revoke should report GrantAlreadyRevoked")
	}
}

// TestClmFolderBuilder_GrantAndRevoke_PreservesOtherPrincipals is a regression test
// for a folder-wide data-loss risk: ChangeSecurityTasks' merge-vs-replace semantics for the
// Security field are undocumented, so Grant/Revoke always send the folder's complete
// security state back (via clmFolderSecurityToWrite), not just the one changed entry.
// The clmtest mock models the pessimistic "replace" interpretation specifically to
// catch a regression to sending just one entry — that would make this test fail with
// the other principals' entries disappearing. folder-contracts is seeded with 9
// entries across all 3 collections (see seed.go); this grants and revokes access for a
// 10th, previously-absent principal ("group-ops") and confirms the original 9 are
// untouched throughout.
func TestClmFolderBuilder_GrantAndRevoke_PreservesOtherPrincipals(t *testing.T) {
	srv, c := clmtest.NewServer(t)
	b := newClmFolderBuilder(c, true, nil)
	ctx := context.Background()

	before := srv.FolderSecurity("folder-contracts")
	if total := len(before.Groups) + len(before.Roles) + len(before.Users); total != 9 {
		t.Fatalf("expected folder-contracts seeded with 9 entries total, got %d: %+v", total, before)
	}

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}
	groupResource, err := parseIntoClmGroupResource(&client.ClmGroup{Name: "Operations", Href: srv.GroupHref("group-ops")})
	if err != nil {
		t.Fatalf("parseIntoClmGroupResource: %v", err)
	}
	ent := &v2.Entitlement{Slug: "view", Resource: folderResource}

	if _, annos, err := b.Grant(ctx, groupResource, ent); err != nil {
		t.Fatalf("Grant: %v", err)
	} else if hasAlreadyExists(annos) {
		t.Error("first Grant should not report GrantAlreadyExists")
	}

	afterGrant := srv.FolderSecurity("folder-contracts")
	if len(afterGrant.Groups) != 3 { // group-legal, group-finance, + the new group-ops
		t.Fatalf("expected 3 group entries after granting a new group principal, got %d: %+v", len(afterGrant.Groups), afterGrant.Groups)
	}
	assertGroupsPreserved(t, before.Groups, afterGrant.Groups, "Grant")
	assertRolesPreserved(t, before.Roles, afterGrant.Roles, "Grant")
	assertUsersPreserved(t, before.Users, afterGrant.Users, "Grant")

	grantObj := &v2.Grant{Principal: groupResource, Entitlement: ent}
	if annos, err := b.Revoke(ctx, grantObj); err != nil {
		t.Fatalf("Revoke: %v", err)
	} else if hasAlreadyRevoked(annos) {
		t.Error("first Revoke should not report GrantAlreadyRevoked")
	}

	afterRevoke := srv.FolderSecurity("folder-contracts")
	if len(afterRevoke.Groups) != 3 { // still 3 (NoAccess, not removed)
		t.Fatalf("expected still 3 group entries after Revoke (NoAccess, not removed), got %d: %+v", len(afterRevoke.Groups), afterRevoke.Groups)
	}
	assertGroupsPreserved(t, before.Groups, afterRevoke.Groups, "Revoke")
	assertRolesPreserved(t, before.Roles, afterRevoke.Roles, "Revoke")
	assertUsersPreserved(t, before.Users, afterRevoke.Users, "Revoke")
}

func assertGroupsPreserved(t *testing.T, before, after []client.ClmGroupSecurityEntry, when string) {
	t.Helper()
	for _, want := range before {
		i := clmFindGroupSecurityIndex(after, want.Href)
		if i < 0 {
			t.Errorf("expected pre-existing group entry for %s to survive %s, but it's gone; got %+v", want.Href, when, after)
			continue
		}
		if after[i].AccessType != want.AccessType {
			t.Errorf("after %s: group entry for %s changed AccessType — before: %q, after: %q", when, want.Href, want.AccessType, after[i].AccessType)
		}
	}
}

func assertRolesPreserved(t *testing.T, before, after []client.ClmRoleSecurityEntry, when string) {
	t.Helper()
	for _, want := range before {
		i := clmFindRoleSecurityIndex(after, want.Item)
		if i < 0 {
			t.Errorf("expected pre-existing role entry for %s to survive %s, but it's gone; got %+v", want.Item, when, after)
			continue
		}
		if after[i].AccessType != want.AccessType {
			t.Errorf("after %s: role entry for %s changed AccessType — before: %q, after: %q", when, want.Item, want.AccessType, after[i].AccessType)
		}
	}
}

func assertUsersPreserved(t *testing.T, before, after []client.ClmUserSecurityEntry, when string) {
	t.Helper()
	for _, want := range before {
		i := clmFindUserSecurityIndex(after, want.Href)
		if i < 0 {
			t.Errorf("expected pre-existing user entry for %s to survive %s, but it's gone; got %+v", want.Href, when, after)
			continue
		}
		if after[i].AccessType != want.AccessType {
			t.Errorf("after %s: user entry for %s changed AccessType — before: %q, after: %q", when, want.Href, want.AccessType, after[i].AccessType)
		}
	}
}

// TestClmFolderBuilder_GrantAndRevoke_ToleratesBareIDOnRead is a regression test: the
// CLM API's read-side Href representation isn't confirmed to always match the exact
// Href shape client.GroupHref constructs on the write side. Grant/Revoke's
// existence checks compare via clmIDFromHref (not raw equality) specifically so a bare
// ID and a full Href ending in that ID are still treated as the same principal — if
// the API ever returns Href as a bare ID, a raw-equality comparison would never match,
// and Revoke in particular would silently report GrantAlreadyRevoked without ever
// patching AccessType to NoAccess, leaving the grant active. This seeds a
// folder-security entry with a bare-ID Href directly (bypassing Grant) to simulate
// that read-side shape.
func TestClmFolderBuilder_GrantAndRevoke_ToleratesBareIDOnRead(t *testing.T) {
	srv, c := clmtest.NewServer(t)
	b := newClmFolderBuilder(c, true, nil)
	ctx := context.Background()

	// Seed folder-templates' group Security entry with a bare group ID, not the full
	// Href client.GroupHref would construct.
	if _, err := c.PatchFolderSecurity(ctx, "folder-templates", client.ClmFolderSecurityWrite{
		Groups: []client.ClmGroupSecurityEntry{{AccessType: client.ClmAccessTypeViewEdit, Href: "group-ops"}},
	}); err != nil {
		t.Fatalf("PatchFolderSecurity (seed): %v", err)
	}

	folderResource, err := rs.NewResource("Templates", clmFolderResourceType, "folder-templates")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}
	groupResource, err := parseIntoClmGroupResource(&client.ClmGroup{Name: "Operations", Href: srv.GroupHref("group-ops")})
	if err != nil {
		t.Fatalf("parseIntoClmGroupResource: %v", err)
	}
	ent := &v2.Entitlement{Slug: "view_edit", Resource: folderResource}

	// Grant for the same tier must recognize the bare-ID entry as already granted.
	if _, annos, err := b.Grant(ctx, groupResource, ent); err != nil {
		t.Fatalf("Grant: %v", err)
	} else if !hasAlreadyExists(annos) {
		t.Error("Grant should recognize a bare-ID entry.Href as already granted, not duplicate it")
	}
	if groups := srv.FolderSecurity("folder-templates").Groups; len(groups) != 1 {
		t.Fatalf("expected still exactly one entry, got %d: %+v", len(groups), groups)
	}

	// Revoke must actually patch AccessType to NoAccess, not silently no-op.
	grantObj := &v2.Grant{Principal: groupResource, Entitlement: ent}
	if annos, err := b.Revoke(ctx, grantObj); err != nil {
		t.Fatalf("Revoke: %v", err)
	} else if hasAlreadyRevoked(annos) {
		t.Fatal("Revoke incorrectly reported GrantAlreadyRevoked for a bare-ID entry.Href — access was left in place instead of being revoked")
	}
	groups := srv.FolderSecurity("folder-templates").Groups
	if len(groups) != 1 || groups[0].AccessType != client.ClmAccessTypeNoAccess {
		t.Fatalf("expected the entry's AccessType to become NoAccess after Revoke, got %+v", groups)
	}
}

// clmIdentityOnlyResource builds a Resource with nothing but Id — the shape pebble's
// V3EntitlementToV2 hands Grant/Revoke on every read.
func clmIdentityOnlyResource(resourceType *v2.ResourceType, resourceID string) *v2.Resource {
	return &v2.Resource{
		Id: &v2.ResourceId{ResourceType: resourceType.Id, Resource: resourceID},
	}
}

// TestClmFolderBuilder_GrantAndRevoke_SurvivesIdentityOnlyPrincipal is a regression
// test: passes an identity-only principal (unlike every other test in this file, which
// uses a fully-populated resource) to confirm Href is still derivable.
func TestClmFolderBuilder_GrantAndRevoke_SurvivesIdentityOnlyPrincipal(t *testing.T) {
	srv, c := clmtest.NewServer(t)
	b := newClmFolderBuilder(c, true, nil)
	ctx := context.Background()

	folderResource, err := rs.NewResource("Templates", clmFolderResourceType, "folder-templates")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	t.Run("clm_group principal", func(t *testing.T) {
		principal := clmIdentityOnlyResource(clmGroupResourceType, "group-ops")
		ent := &v2.Entitlement{Slug: "view", Resource: folderResource}

		if _, _, err := b.Grant(ctx, principal, ent); err != nil {
			t.Fatalf("Grant with an identity-only principal: %v", err)
		}
		groups := srv.FolderSecurity("folder-templates").Groups
		if len(groups) != 1 || groups[0].AccessType != client.ClmAccessTypeView {
			t.Fatalf("expected one View group entry after Grant, got %+v", groups)
		}
		// folder-templates starts with no group entries (clmPreferredHref's fallback
		// branch), so this is the specific Href client.GroupHref must have derived.
		if want := srv.GroupHref("group-ops"); groups[0].Href != want {
			t.Errorf("expected Grant to write Href %q, got %q", want, groups[0].Href)
		}

		grantObj := &v2.Grant{Principal: principal, Entitlement: ent}
		annos, err := b.Revoke(ctx, grantObj)
		if err != nil {
			t.Fatalf("Revoke with an identity-only principal: %v", err)
		}
		// If the derived Href ever stopped matching the entry Grant wrote,
		// clmFindGroupSecurityIndex would return -1 and Revoke would report
		// GrantAlreadyRevoked with a nil error instead of actually revoking — asserting
		// only err == nil would still pass while access was silently left in place.
		if hasAlreadyRevoked(annos) {
			t.Fatal("Revoke incorrectly reported GrantAlreadyRevoked — the derived Href didn't match the entry Grant wrote")
		}
		groups = srv.FolderSecurity("folder-templates").Groups
		if len(groups) != 1 || groups[0].AccessType != client.ClmAccessTypeNoAccess {
			t.Fatalf("expected the entry's AccessType to become NoAccess after Revoke, got %+v", groups)
		}
	})

	t.Run("clm_member principal", func(t *testing.T) {
		principal := clmIdentityOnlyResource(clmMemberResourceType, "member-dave")
		ent := &v2.Entitlement{Slug: "view", Resource: folderResource}

		if _, _, err := b.Grant(ctx, principal, ent); err != nil {
			t.Fatalf("Grant with an identity-only principal: %v", err)
		}
		users := srv.FolderSecurity("folder-templates").Users
		if len(users) != 1 || users[0].AccessType != client.ClmAccessTypeView {
			t.Fatalf("expected one View user entry after Grant, got %+v", users)
		}
		// folder-templates starts with no user entries (clmPreferredHref's fallback
		// branch), so this is the specific Href client.MemberHref must have derived.
		if want := srv.MemberHref("member-dave"); users[0].Href != want {
			t.Errorf("expected Grant to write Href %q, got %q", want, users[0].Href)
		}

		grantObj := &v2.Grant{Principal: principal, Entitlement: ent}
		annos, err := b.Revoke(ctx, grantObj)
		if err != nil {
			t.Fatalf("Revoke with an identity-only principal: %v", err)
		}
		// Same rationale as the clm_group subtest above.
		if hasAlreadyRevoked(annos) {
			t.Fatal("Revoke incorrectly reported GrantAlreadyRevoked — the derived Href didn't match the entry Grant wrote")
		}
		users = srv.FolderSecurity("folder-templates").Users
		if len(users) != 1 || users[0].AccessType != client.ClmAccessTypeNoAccess {
			t.Fatalf("expected the entry's AccessType to become NoAccess after Revoke, got %+v", users)
		}
	})
}

// TestClmFolderBuilder_GrantAndRevoke_RejectEmptyPrincipalID is a regression test for
// both bot-flagged findings on this file: an empty principal.Id.Resource must be
// rejected before Grant or Revoke touch write.Groups/Roles/Users, for all three
// principal kinds — the role branch has no other guard (roleName is compared/written
// directly), and the group/member branches' own guard (inside clmPreferredHref, or
// clmIDFromHref's reduction of "" to "") must not be bypassed by this earlier check
// firing instead of it.
func TestClmFolderBuilder_GrantAndRevoke_RejectEmptyPrincipalID(t *testing.T) {
	_, c := clmtest.NewServer(t)
	b := newClmFolderBuilder(c, true, nil)
	ctx := context.Background()

	folderResource, err := rs.NewResource("Templates", clmFolderResourceType, "folder-templates")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}
	ent := &v2.Entitlement{Slug: "view", Resource: folderResource}

	for _, resourceType := range []*v2.ResourceType{clmGroupResourceType, clmRoleResourceType, clmMemberResourceType} {
		t.Run(resourceType.Id, func(t *testing.T) {
			principal := clmIdentityOnlyResource(resourceType, "")

			if _, _, err := b.Grant(ctx, principal, ent); err == nil {
				t.Error("expected Grant to reject an empty principal ID, got nil error")
			}

			grantObj := &v2.Grant{Principal: principal, Entitlement: ent}
			if _, err := b.Revoke(ctx, grantObj); err == nil {
				t.Error("expected Revoke to reject an empty principal ID, got nil error")
			}
		})
	}
}

// TestClmFolderBuilder_GrantAndRevoke_RejectEmptyFolderID is a regression test for the
// same class of bug as the principal-ID guard above, applied to the folder itself:
// parseIntoClmFolderResource derives a clm_folder's ID via clmIDFromHref(folder.Href)
// with no non-empty check, so an empty folderID must be rejected before it reaches
// GetFolderFresh/PatchFolderSecurity — otherwise it would build a URL hitting the
// folders collection root instead of failing clearly client-side.
func TestClmFolderBuilder_GrantAndRevoke_RejectEmptyFolderID(t *testing.T) {
	_, c := clmtest.NewServer(t)
	b := newClmFolderBuilder(c, true, nil)
	ctx := context.Background()

	principal := clmIdentityOnlyResource(clmMemberResourceType, "member-dave")
	emptyFolder := clmIdentityOnlyResource(clmFolderResourceType, "")
	ent := &v2.Entitlement{Slug: "view", Resource: emptyFolder}

	if _, _, err := b.Grant(ctx, principal, ent); err == nil {
		t.Error("expected Grant to reject an empty folder ID, got nil error")
	}

	grantObj := &v2.Grant{Principal: principal, Entitlement: ent}
	if _, err := b.Revoke(ctx, grantObj); err == nil {
		t.Error("expected Revoke to reject an empty folder ID, got nil error")
	}
}

// TestClmFolderBuilder_Grant_SurvivesIdentityOnlyPrincipal_SampleBranch covers the
// clmPreferredHref branch TestClmFolderBuilder_GrantAndRevoke_SurvivesIdentityOnlyPrincipal
// doesn't: folder-templates always starts with no security entries, so every Grant
// there hits clmPreferredHref's fallback (client.GroupHref/MemberHref) — the newer,
// riskier sample branch (deriving a written Href from an existing folder-security
// entry) never runs. folder-contracts is already seeded with real group/user security
// entries (clmtest/seed.go), so granting a DIFFERENT group/member there exercises the
// sample branch. Both existing samples are moved onto an alternate host first —
// otherwise the sample-derived Href and the fallback-derived one (both built from the
// same base URL and ID shape) would be byte-identical, and this test would pass whether
// or not the sample branch actually ran.
func TestClmFolderBuilder_Grant_SurvivesIdentityOnlyPrincipal_SampleBranch(t *testing.T) {
	srv, c := clmtest.NewServer(t)
	b := newClmFolderBuilder(c, true, nil)
	ctx := context.Background()

	const sampleHost = "https://other.example.com"
	altGroupLegalHref := fmt.Sprintf("%s/v2/%s/groups/group-legal", sampleHost, clmtest.AccountID)
	srv.SetFolderGroupSecurityHref("folder-contracts", "group-legal", altGroupLegalHref)
	altGroupFinanceHref := fmt.Sprintf("%s/v2/%s/groups/group-finance", sampleHost, clmtest.AccountID)
	srv.SetFolderGroupSecurityHref("folder-contracts", "group-finance", altGroupFinanceHref)
	altMemberBobHref := fmt.Sprintf("%s/v2/%s/members/%s", sampleHost, clmtest.AccountID, "member-bob")
	srv.SetFolderUserSecurityHref("folder-contracts", "member-bob", altMemberBobHref)

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	t.Run("clm_group principal", func(t *testing.T) {
		// group-ops is not among folder-contracts' existing entries (group-legal,
		// group-finance), so clmPreferredHref must derive group-ops' Href from one of
		// those samples via clmHrefWithID, not just echo a pre-existing entry.
		principal := clmIdentityOnlyResource(clmGroupResourceType, "group-ops")
		ent := &v2.Entitlement{Slug: "view", Resource: folderResource}

		if _, _, err := b.Grant(ctx, principal, ent); err != nil {
			t.Fatalf("Grant with an identity-only principal: %v", err)
		}
		groups := srv.FolderSecurity("folder-contracts").Groups
		wantHref := fmt.Sprintf("%s/v2/%s/groups/group-ops", sampleHost, clmtest.AccountID)
		var found *client.ClmGroupSecurityEntry
		for i := range groups {
			if groups[i].Href == wantHref {
				found = &groups[i]
			}
		}
		if found == nil {
			t.Fatalf("expected a group-ops entry with the sample-derived Href %q, got %+v", wantHref, groups)
			return
		}
		if found.AccessType != client.ClmAccessTypeView {
			t.Errorf("expected View AccessType, got %q", found.AccessType)
		}
	})

	t.Run("clm_member principal", func(t *testing.T) {
		// member-dave is not folder-contracts' existing member entry (member-bob), so
		// clmPreferredHref must derive member-dave's Href from that sample.
		principal := clmIdentityOnlyResource(clmMemberResourceType, "member-dave")
		ent := &v2.Entitlement{Slug: "view", Resource: folderResource}

		if _, _, err := b.Grant(ctx, principal, ent); err != nil {
			t.Fatalf("Grant with an identity-only principal: %v", err)
		}
		users := srv.FolderSecurity("folder-contracts").Users
		wantHref := fmt.Sprintf("%s/v2/%s/members/member-dave", sampleHost, clmtest.AccountID)
		var found *client.ClmUserSecurityEntry
		for i := range users {
			if users[i].Href == wantHref {
				found = &users[i]
			}
		}
		if found == nil {
			t.Fatalf("expected a member-dave entry with the sample-derived Href %q, got %+v", wantHref, users)
			return
		}
		if found.AccessType != client.ClmAccessTypeView {
			t.Errorf("expected View AccessType, got %q", found.AccessType)
		}
	})
}

func hasAlreadyExists(annos annotations.Annotations) bool {
	return annos.Contains(&v2.GrantAlreadyExists{})
}

func hasAlreadyRevoked(annos annotations.Annotations) bool {
	return annos.Contains(&v2.GrantAlreadyRevoked{})
}

// storeWithSyncedClmRoles runs clm_role List over every page, leaving the session store
// as a real sync would before the folders' Grants run.
func storeWithSyncedClmRoles(t *testing.T, c *client.Client) *fakeSessionStore {
	t.Helper()

	store := newFakeSessionStore()
	listClmRolePages(t, newClmRoleBuilder(c, true), store, 3)
	return store
}
