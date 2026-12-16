package connector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/conductorone/baton-docusign/pkg/client"
	"github.com/conductorone/baton-docusign/pkg/client/clmtest"
	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
	"github.com/conductorone/baton-sdk/pkg/pagination"
	rs "github.com/conductorone/baton-sdk/pkg/types/resource"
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
	b := newClmFolderBuilder(badClient, true)
	ctx := context.Background()

	resources, _, err := b.List(ctx, nil, rs.SyncOpAttrs{PageToken: pagination.Token{Size: 10}})
	if err == nil {
		t.Fatal("expected List to fail when CLM is unavailable, got nil error")
	}
	if len(resources) != 0 {
		t.Errorf("expected zero resources on a hard failure, got %d", len(resources))
	}
}

// The first call emits the root folder alone when the account has no other system folder; the
// folders under it come from the following calls.
func TestClmFolderBuilder_List(t *testing.T) {
	_, clmClient := clmtest.NewServer(t)
	folderBuilder := newClmFolderBuilder(clmClient, true)
	ctx := context.Background()

	roots, syncResults, err := folderBuilder.List(ctx, nil, rs.SyncOpAttrs{PageToken: pagination.Token{Size: 1}})
	if err != nil {
		t.Fatalf("List(first call): %v", err)
	}
	if len(roots) != 1 || roots[0].Id.Resource != "folder-root" || syncResults.NextPageToken == "" {
		t.Fatalf("expected the first call to return only the root folder and a token for its search, got %v (next %q)", roots, syncResults.NextPageToken)
	}

	var children []*v2.Resource
	pageToken := syncResults.NextPageToken
	for i := 0; i < 10; i++ {
		resources, syncResults, err := folderBuilder.List(ctx, nil, rs.SyncOpAttrs{PageToken: pagination.Token{Size: 1, Token: pageToken}})
		if err != nil {
			t.Fatalf("List page %d: %v", i, err)
		}
		children = append(children, resources...)
		pageToken = syncResults.NextPageToken
		if pageToken == "" {
			break
		}
	}

	if len(children) != 2 {
		t.Fatalf("expected 2 CLM folders under the root (templates, contracts), got %d", len(children))
	}
}

func TestClmFolderBuilder_List_ReturnsSearchErrors(t *testing.T) {
	srv, clmClient := clmtest.NewServer(t)
	srv.ForceFolderSearchError("folder-root", http.StatusNotFound, 103)
	folderBuilder := newClmFolderBuilder(clmClient, true)

	_, firstResults, err := folderBuilder.List(context.Background(), nil, rs.SyncOpAttrs{})
	if err != nil {
		t.Fatalf("List(first call): %v", err)
	}

	_, _, err = folderBuilder.List(context.Background(), nil, rs.SyncOpAttrs{PageToken: pagination.Token{Token: firstResults.NextPageToken}})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for a failing folder search, got %v", err)
	}
}

// A system folder whose lookup answers 400, 403 or 404 is skipped, whatever the CLM ErrorCode;
// the root and the other system folders are still emitted and searched.
func TestClmFolderBuilder_List_SkipsSystemFolderWhoseLookupIsRejected(t *testing.T) {
	tests := []struct {
		name       string
		httpStatus int
		errorCode  int
	}{
		{"404 with ErrorCode 108", http.StatusNotFound, 108},
		{"404 with another ErrorCode", http.StatusNotFound, 104},
		{"404 without ErrorCode", http.StatusNotFound, 0},
		{"403", http.StatusForbidden, 0},
		{"400", http.StatusBadRequest, 0},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			srv, clmClient := clmtest.NewServer(t)
			srv.SeedFolderTree()
			srv.ForceSystemFolderError("home", testCase.httpStatus, testCase.errorCode)
			folderBuilder := newClmFolderBuilder(clmClient, true)

			topLevelFolders, _, err := folderBuilder.List(context.Background(), nil, rs.SyncOpAttrs{})
			if err != nil {
				t.Fatalf("List(first call): %v", err)
			}
			var gotIDs []string
			for _, folderResource := range topLevelFolders {
				gotIDs = append(gotIDs, folderResource.Id.Resource)
			}
			if wantIDs := []string{"folder-root", "folder-other-sources", "folder-salesforce"}; !slices.Equal(gotIDs, wantIDs) {
				t.Errorf("top-level folders = %v, want %v", gotIDs, wantIDs)
			}

			listAllClmFolders(t, folderBuilder)
			var scopeHrefs []string
			for _, requestBody := range srv.FolderSearchRequestBodies() {
				inFolder, ok := requestBody["InFolder"].(map[string]any)
				if !ok {
					t.Fatalf("search request without an InFolder object: %v", requestBody)
				}
				scopeHrefs = append(scopeHrefs, fmt.Sprint(inFolder["Href"]))
			}
			wantScopeHrefs := []string{srv.FolderHref("folder-root"), srv.FolderHref("folder-other-sources"), srv.FolderHref("folder-salesforce")}
			if !slices.Equal(scopeHrefs, wantScopeHrefs) {
				t.Errorf("searched scopes = %v, want %v", scopeHrefs, wantScopeHrefs)
			}
		})
	}
}

// A system folder lookup that fails with a retryable server error fails List instead of skipping the folder.
func TestClmFolderBuilder_List_SystemFolderServerErrorFailsSync(t *testing.T) {
	for _, httpStatus := range []int{http.StatusInternalServerError, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(httpStatus), func(t *testing.T) {
			srv, clmClient := clmtest.NewServer(t)
			srv.SeedFolderTree()
			srv.ForceSystemFolderError("home", httpStatus, 0)
			folderBuilder := newClmFolderBuilder(clmClient, true)

			_, _, err := folderBuilder.List(context.Background(), nil, rs.SyncOpAttrs{})
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("expected Unavailable for a system folder lookup answering %d, got %v", httpStatus, err)
			}
		})
	}
}

// A root folder lookup that answers 404 fails List instead of being skipped like a system folder.
func TestClmFolderBuilder_List_RootFolderNotFoundFailsSync(t *testing.T) {
	srv, clmClient := clmtest.NewServer(t)
	srv.SeedFolderTree()
	srv.ForceSystemFolderError("root", http.StatusNotFound, 0)
	folderBuilder := newClmFolderBuilder(clmClient, true)

	resources, _, err := folderBuilder.List(context.Background(), nil, rs.SyncOpAttrs{})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for a root folder lookup answering 404, got %v", err)
	}
	if len(resources) != 0 {
		t.Fatalf("expected no resources when the root folder lookup fails, got %d", len(resources))
	}
}

// listAllClmFolders drives List the way the SDK does, feeding each call the token the last one
// returned, and returns every emitted folder (repeats included) and the number of calls.
func listAllClmFolders(t *testing.T, folderBuilder *clmFolderBuilder) ([]*v2.Resource, int) {
	t.Helper()

	var emitted []*v2.Resource
	pageToken := ""
	for calls := 1; calls <= 100; calls++ { // safety bound for the test loop itself
		resources, syncResults, err := folderBuilder.List(context.Background(), nil, rs.SyncOpAttrs{PageToken: pagination.Token{Size: 100, Token: pageToken}})
		if err != nil {
			t.Fatalf("List call %d: %v", calls, err)
		}
		emitted = append(emitted, resources...)
		pageToken = syncResults.NextPageToken
		if pageToken == "" {
			return emitted, calls
		}
	}
	t.Fatal("List did not finish within 100 calls")
	return nil, 0
}

// The first call emits the root and every system folder, none with a parent or a ChildResourceType;
// each of them is then searched once, root first, even where one sits inside another's tree.
func TestClmFolderBuilder_List_EmitsSystemFoldersWithoutParents(t *testing.T) {
	srv, clmClient := clmtest.NewServer(t)
	srv.SeedFolderTree()
	folderBuilder := newClmFolderBuilder(clmClient, true)

	topLevelFolders, syncResults, err := folderBuilder.List(context.Background(), nil, rs.SyncOpAttrs{})
	if err != nil {
		t.Fatalf("List(first call): %v", err)
	}
	if syncResults.NextPageToken == "" {
		t.Fatal("expected a token for the searches still to run")
	}

	var gotIDs []string
	for _, folderResource := range topLevelFolders {
		gotIDs = append(gotIDs, folderResource.Id.Resource)
		if folderResource.ParentResourceId != nil {
			t.Errorf("folder %s: expected no parent, got %v", folderResource.Id.Resource, folderResource.ParentResourceId)
		}
		folderAnnos := annotations.Annotations(folderResource.Annotations)
		hasChild, err := folderAnnos.Pick(&v2.ChildResourceType{})
		if err != nil || hasChild {
			t.Errorf("folder %s: expected no ChildResourceType annotation (picked %v, err %v)", folderResource.Id.Resource, hasChild, err)
		}
	}
	wantIDs := []string{"folder-root", "folder-home", "folder-other-sources", "folder-salesforce"}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Errorf("top-level folders = %v, want %v", gotIDs, wantIDs)
	}
}

// listAllClmFolders over the seeded tree: the root's search returns 347 folders (every folder under it
// except the 2 under Trash, Home's tree not being under it), Other Sources' 61, Salesforce's 60, Home's 3.
// That is 1 + 4 + 1 + 1 + 1 calls: the first call, then 100-folder pages for the root and one page for
// each other scope.
func TestClmFolderBuilder_List_SearchesEachScope(t *testing.T) {
	srv, clmClient := clmtest.NewServer(t)
	srv.SeedFolderTree()

	emitted, calls := listAllClmFolders(t, newClmFolderBuilder(clmClient, true))

	if calls != 8 {
		t.Errorf("expected 8 List calls, got %d", calls)
	}

	timesEmitted := map[string]int{}
	for _, folderResource := range emitted {
		timesEmitted[folderResource.Id.Resource]++
	}
	// Salesforce is emitted by the first call, the root's search and Other Sources' search; its own
	// search skips it. Its children are in the root's, Other Sources' and its own.
	if timesEmitted["folder-salesforce"] != 3 || timesEmitted["folder-salesforce-001"] != 3 {
		t.Errorf("expected folder-salesforce and folder-salesforce-001 emitted 3 times each, got %d and %d", timesEmitted["folder-salesforce"], timesEmitted["folder-salesforce-001"])
	}
	// 354 seeded folders less the 2 under Trash.
	if len(timesEmitted) != 352 {
		t.Errorf("expected 352 distinct folders, got %d", len(timesEmitted))
	}
	for _, trashedID := range []string{"folder-trash-20261103", "folder-trash-old-contracts"} {
		if timesEmitted[trashedID] != 0 {
			t.Errorf("expected %s, under Trash, not to be emitted", trashedID)
		}
	}

	var scopeHrefs []string
	for _, requestBody := range srv.FolderSearchRequestBodies() {
		inFolder, ok := requestBody["InFolder"].(map[string]any)
		if !ok {
			t.Fatalf("search request without an InFolder object: %v", requestBody)
		}
		scopeHrefs = append(scopeHrefs, fmt.Sprint(inFolder["Href"]))
	}
	wantScopeHrefs := []string{srv.FolderHref("folder-root"), srv.FolderHref("folder-home"), srv.FolderHref("folder-other-sources"), srv.FolderHref("folder-salesforce")}
	if !slices.Equal(scopeHrefs, wantScopeHrefs) {
		t.Errorf("searched scopes = %v, want %v", scopeHrefs, wantScopeHrefs)
	}
}

func TestClmFolderBuilder_StaticEntitlements(t *testing.T) {
	_, c := clmtest.NewServer(t)
	b := newClmFolderBuilder(c, true)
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
	b := newClmFolderBuilder(c, true)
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

	grants, _, err := newClmFolderBuilder(c, true).Grants(context.Background(), folderResource, rs.SyncOpAttrs{Session: store})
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
	if store.getManyCalls != 1 {
		t.Errorf("expected one session read per folder, got %d", store.getManyCalls)
	}
}

func TestClmFolderBuilder_Grants_SkipsRolesWhenClmRoleIsNotSynced(t *testing.T) {
	_, c := clmtest.NewServer(t)
	store := newFakeSessionStore()
	store.getManyErr = errors.New("the session store must not be read")

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	grants, _, err := newClmFolderBuilder(c, false).Grants(context.Background(), folderResource, rs.SyncOpAttrs{Session: store})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}
	if len(grants) != 2 {
		t.Errorf("expected only the group and member grants, got %d: %+v", len(grants), grants)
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

	grants, _, err := newClmFolderBuilder(c, true).Grants(context.Background(), folderResource, rs.SyncOpAttrs{Session: newFakeSessionStore()})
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

// A folder CLM no longer knows answers 404 on the re-read too, so Grants returns NotFound and the SDK skips it.
func TestClmFolderBuilder_Grants_DeletedFolderIsNotFound(t *testing.T) {
	_, c := clmtest.NewServer(t)
	builder := newClmFolderBuilder(c, true)

	folderResource, err := rs.NewResource("Gone", clmFolderResourceType, "folder-gone")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	if _, _, err := builder.Grants(context.Background(), folderResource, rs.SyncOpAttrs{}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for a deleted folder, got %v", err)
	}
}

// A folder that reads fine without Security but 404s with it fails the sync instead of being skipped.
func TestClmFolderBuilder_Grants_UnreadableSecurityFails(t *testing.T) {
	srv, c := clmtest.NewServer(t)
	srv.SetFolderSecurityNotFound("folder-contracts")
	builder := newClmFolderBuilder(c, true)

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	if _, _, err := builder.Grants(context.Background(), folderResource, rs.SyncOpAttrs{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for a folder whose security can't be read, got %v", err)
	}
}

// A failing re-read returns its own error instead of the first 404, so a transient error never skips grants silently.
func TestClmFolderBuilder_Grants_ReReadErrorIsReturned(t *testing.T) {
	srv, c := clmtest.NewServer(t)
	srv.SetFolderSecurityNotFound("folder-contracts")
	srv.SetFolderPlainReadFails("folder-contracts")
	builder := newClmFolderBuilder(c, true)

	folderResource, err := rs.NewResource("Contracts", clmFolderResourceType, "folder-contracts")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	_, _, err = builder.Grants(context.Background(), folderResource, rs.SyncOpAttrs{})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("expected the re-read's Unavailable error, got %v", err)
	}
	if !strings.Contains(err.Error(), "security returned not found") {
		t.Fatalf("expected the error to say the security read returned not found, got %v", err)
	}
}

func TestClmFolderBuilder_Grants_PropagatesSessionReadError(t *testing.T) {
	_, c := clmtest.NewServer(t)
	b := newClmFolderBuilder(c, true)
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

func TestClmFolderBuilder_Grants_ShippedRolesSkipSessionRead(t *testing.T) {
	_, c := clmtest.NewServer(t)
	ctx := context.Background()

	if _, err := c.PatchFolderSecurity(ctx, "folder-templates", client.ClmFolderSecurityWrite{
		Roles: []client.ClmRoleSecurityEntry{{AccessType: client.ClmAccessTypeView, Item: "FullSubscriber"}},
	}); err != nil {
		t.Fatalf("PatchFolderSecurity (seed): %v", err)
	}
	store := newFakeSessionStore()
	store.getManyErr = errors.New("the session store must not be read")

	folderResource, err := rs.NewResource("Templates", clmFolderResourceType, "folder-templates")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	grants, _, err := newClmFolderBuilder(c, true).Grants(ctx, folderResource, rs.SyncOpAttrs{Session: store})
	if err != nil {
		t.Fatalf("Grants: %v", err)
	}
	if len(grants) != 1 || grants[0].Principal.Id.Resource != "FullSubscriber" {
		t.Errorf("expected only the FullSubscriber grant, got %+v", grants)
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

	b := newClmFolderBuilder(c, true)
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

	b := newClmFolderBuilder(c, true)
	folderResource, err := rs.NewResource("Templates", clmFolderResourceType, "folder-templates")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	grants, _, err := b.Grants(observedCtx, folderResource, rs.SyncOpAttrs{})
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

	b := newClmFolderBuilder(c, true)
	folderResource, err := rs.NewResource("Templates", clmFolderResourceType, "folder-templates")
	if err != nil {
		t.Fatalf("NewResource: %v", err)
	}

	grants, _, err := b.Grants(observedCtx, folderResource, rs.SyncOpAttrs{})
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
	b := newClmFolderBuilder(c, true)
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
	b := newClmFolderBuilder(c, true)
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
	b := newClmFolderBuilder(c, true)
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
	b := newClmFolderBuilder(c, true)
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
	b := newClmFolderBuilder(c, true)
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
	b := newClmFolderBuilder(c, true)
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
	b := newClmFolderBuilder(c, true)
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
