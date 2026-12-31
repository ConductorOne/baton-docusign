package connector

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/conductorone/baton-docusign/pkg/client"
	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
	"github.com/conductorone/baton-sdk/pkg/connectorbuilder"
	"github.com/conductorone/baton-sdk/pkg/session"
	"github.com/conductorone/baton-sdk/pkg/types/grant"
	rs "github.com/conductorone/baton-sdk/pkg/types/resource"
	"github.com/conductorone/baton-sdk/pkg/types/sessions"
	"github.com/grpc-ecosystem/go-grpc-middleware/logging/zap/ctxzap"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var _ connectorbuilder.StaticEntitlementSyncerV2 = (*clmFolderBuilder)(nil)

// The three folder-security principal kinds, as passed to logSkippedFolderSecurityEntry
// and (via the principal_kind field) queryable in logs.
const (
	clmFolderPrincipalKindGroup = "group"
	clmFolderPrincipalKindRole  = "role"
	clmFolderPrincipalKindUser  = "user"
)

// clmFolderSecuritySessionPrefix namespaces the session keys holding each folder's security, written by List and read by Grants.
const clmFolderSecuritySessionPrefix = "clm-folder-security"

// The 5 grantable Baton entitlement slugs for CLM folder security, in ascending order
// of access.
const (
	clmFolderSlugView                    = "view"
	clmFolderSlugViewCreate              = "view_create"
	clmFolderSlugViewEdit                = "view_edit"
	clmFolderSlugViewEditDelete          = "view_edit_delete"
	clmFolderSlugViewEditDeleteSetAccess = "view_edit_delete_set_access"
)

// clmFolderEntitlement pairs a grantable Baton entitlement slug with the CLM
// AccessType it corresponds to. Only the 5 named, grantable tiers are exposed —
// InheritFromParentFolder (an absence-of-override marker, not a grant) and Custom (an
// arbitrary flag combination that can't be round-tripped to a single named tier)
// are deliberately excluded.
type clmFolderEntitlement struct {
	slug        string
	accessType  string
	displayName string
}

var clmFolderEntitlements = []clmFolderEntitlement{
	{clmFolderSlugView, client.ClmAccessTypeView, "View"},
	{clmFolderSlugViewCreate, client.ClmAccessTypeViewCreate, "View & Create"},
	{clmFolderSlugViewEdit, client.ClmAccessTypeViewEdit, "View & Edit"},
	{clmFolderSlugViewEditDelete, client.ClmAccessTypeViewEditDelete, "View, Edit, & Delete"},
	{clmFolderSlugViewEditDeleteSetAccess, client.ClmAccessTypeViewEditDeleteSetAccess, "View, Edit, Delete, & Set Access"},
}

// clmFolderBuilder implements resource listing and folder-security entitlements/grants
// for CLM Folders. Uses StaticEntitlementSyncerV2 since every folder shares the same 5
// grantable access tiers (see resource_types.go's SkipEntitlements annotation).
type clmFolderBuilder struct {
	resourceType *v2.ResourceType
	client       *client.Client
	// includeRoles reports whether clm_role is synced; role entries outside client.ClmRoles resolve only to the roles its List recorded.
	includeRoles bool
	// folderIDs, when set, are the only folders List returns; sorted and without duplicates.
	folderIDs []string
}

func (f *clmFolderBuilder) ResourceType(_ context.Context) *v2.ResourceType {
	return clmFolderResourceType
}

// clmSystemFolderTypes are the system folder types that can sit outside the root folder's tree.
var clmSystemFolderTypes = []string{"home", "other sources", "salesforce"}

// List returns the configured folders, or else the root and system folders, on the unparented
// call and a folder's direct children otherwise.
func (f *clmFolderBuilder) List(ctx context.Context, parentResourceID *v2.ResourceId, attr rs.SyncOpAttrs) ([]*v2.Resource, *rs.SyncOpResults, error) {
	if parentResourceID == nil && len(f.folderIDs) > 0 {
		return f.listConfiguredFolder(ctx, attr)
	}

	if parentResourceID == nil {
		rootFolder, annos, err := f.client.GetRootFolder(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("baton-docusign: listing CLM folders: %w", err)
		}
		rootResource, err := parseIntoClmFolderResource(rootFolder, nil)
		if err != nil {
			return nil, nil, err
		}

		topLevelResources := []*v2.Resource{rootResource}
		emittedFolderIDs := map[string]bool{rootResource.Id.Resource: true}
		for _, systemFolderType := range clmSystemFolderTypes {
			systemFolder, systemFolderAnnos, err := f.client.FindSystemFolder(ctx, systemFolderType)
			if err != nil {
				return nil, nil, fmt.Errorf("baton-docusign: listing CLM folders: %w", err)
			}
			if systemFolder == nil {
				logClmSystemFolderNotPresent(ctx, systemFolderType)
				continue
			}
			annos = systemFolderAnnos
			// Emitted with its real parent, so it syncs even if the walk never reaches that parent,
			// and a walk that does reach it emits the same parent.
			var systemFolderParentID *v2.ResourceId
			if systemFolder.ParentFolder != nil {
				systemFolderParentID = &v2.ResourceId{ResourceType: clmFolderResourceType.Id, Resource: clmIDFromHref(systemFolder.ParentFolder.Href)}
			}
			systemFolderResource, err := parseIntoClmFolderResource(systemFolder, systemFolderParentID)
			if err != nil {
				return nil, nil, err
			}
			if emittedFolderIDs[systemFolderResource.Id.Resource] {
				continue
			}
			emittedFolderIDs[systemFolderResource.Id.Resource] = true
			topLevelResources = append(topLevelResources, systemFolderResource)
		}
		return topLevelResources, &rs.SyncOpResults{Annotations: annos}, nil
	}

	var (
		folders            []*client.ClmFolder
		nextPageToken      string
		annos              annotations.Annotations
		subfoldersComplete bool
		err                error
	)
	if attr.PageToken.Token == "" {
		var parentFolder *client.ClmFolder
		parentFolder, subfoldersComplete, annos, err = f.client.GetFolderWithSubfolders(ctx, parentResourceID.Resource)
		if err != nil {
			return nil, nil, fmt.Errorf("baton-docusign: listing CLM folders: %w", err)
		}
		// Stored when the read returned it, so Grants doesn't read the folder again; otherwise Grants reads it.
		if parentFolder.Security != nil {
			err = session.SetManyJSON(ctx, attr.Session, map[string]client.ClmFolderSecurity{parentResourceID.Resource: *parentFolder.Security}, sessions.WithPrefix(clmFolderSecuritySessionPrefix))
			if err != nil {
				return nil, nil, fmt.Errorf("baton-docusign: storing security for CLM folder %s in the session store: %w", parentResourceID.Resource, err)
			}
		}
		if subfoldersComplete {
			folders = parentFolder.Folders.Items
		} else {
			ctxzap.Extract(ctx).Debug("baton-docusign: CLM folder read didn't return all its subfolders, listing them",
				zap.String("folder_id", parentResourceID.Resource),
				zap.Bool("items_present", parentFolder.Folders.Items != nil),
				zap.Int("items", len(parentFolder.Folders.Items)),
				zap.Int("total", parentFolder.Folders.Total),
				zap.Bool("has_next", parentFolder.Folders.Next != ""),
			)
		}
	}
	if !subfoldersComplete {
		folders, nextPageToken, annos, err = f.client.ListChildFolders(ctx, parentResourceID.Resource, client.PageOptions{
			PageSize:  attr.PageToken.Size,
			PageToken: attr.PageToken.Token,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("baton-docusign: listing CLM folders: %w", err)
		}
	}

	resources := make([]*v2.Resource, 0, len(folders))
	for _, folder := range folders {
		folderResource, err := parseIntoClmFolderResource(folder, parentResourceID)
		if err != nil {
			return nil, nil, err
		}
		resources = append(resources, folderResource)
	}

	return resources, &rs.SyncOpResults{
		Annotations:   annos,
		NextPageToken: nextPageToken,
	}, nil
}

// listConfiguredFolder returns one configured folder per page, without its subfolders. The page
// token is the last folder ID read.
func (f *clmFolderBuilder) listConfiguredFolder(ctx context.Context, attr rs.SyncOpAttrs) ([]*v2.Resource, *rs.SyncOpResults, error) {
	folderIndex, alreadyRead := slices.BinarySearch(f.folderIDs, attr.PageToken.Token)
	if alreadyRead {
		folderIndex++
	}
	if folderIndex == len(f.folderIDs) {
		return nil, &rs.SyncOpResults{}, nil
	}

	folderID := f.folderIDs[folderIndex]
	folder, annos, err := f.client.GetFolder(ctx, folderID, "Security")
	if err != nil {
		return nil, nil, fmt.Errorf("baton-docusign: listing CLM folder %s from docusign-clm-folder-ids: %w", folderID, err)
	}
	// No ChildResourceType annotation, so the SDK never lists its subfolders.
	folderResource, err := rs.NewResource(folder.Name, clmFolderResourceType, clmIDFromHref(folder.Href))
	if err != nil {
		return nil, nil, fmt.Errorf("baton-docusign: failed to build CLM folder resource: %w", err)
	}
	// Stored when the read returned it, so Grants doesn't read the folder again.
	if folder.Security != nil {
		err = session.SetManyJSON(ctx, attr.Session, map[string]client.ClmFolderSecurity{folderResource.Id.Resource: *folder.Security}, sessions.WithPrefix(clmFolderSecuritySessionPrefix))
		if err != nil {
			return nil, nil, fmt.Errorf("baton-docusign: storing security for CLM folder %s in the session store: %w", folderID, err)
		}
	}

	nextPageToken := ""
	if folderIndex+1 < len(f.folderIDs) {
		nextPageToken = folderID
	}
	return []*v2.Resource{folderResource}, &rs.SyncOpResults{NextPageToken: nextPageToken, Annotations: annos}, nil
}

// Entitlements returns nil — the SDK does not call this when StaticEntitlementSyncerV2
// is implemented (see StaticEntitlements below).
func (f *clmFolderBuilder) Entitlements(_ context.Context, _ *v2.Resource, _ rs.SyncOpAttrs) ([]*v2.Entitlement, *rs.SyncOpResults, error) {
	return nil, nil, nil
}

// StaticEntitlements declares the 5 grantable folder-security tiers, stamped by the
// SDK onto every synced clm_folder resource.
func (f *clmFolderBuilder) StaticEntitlements(_ context.Context, _ rs.SyncOpAttrs) ([]*v2.Entitlement, *rs.SyncOpResults, error) {
	ents := make([]*v2.Entitlement, 0, len(clmFolderEntitlements))
	for _, fe := range clmFolderEntitlements {
		ents = append(ents, v2.Entitlement_builder{
			Slug:        fe.slug,
			DisplayName: fe.displayName,
			Description: fmt.Sprintf("%s access to the folder", fe.displayName),
			Purpose:     v2.Entitlement_PURPOSE_VALUE_PERMISSION,
			GrantableTo: []*v2.ResourceType{clmMemberResourceType, clmGroupResourceType, clmRoleResourceType},
		}.Build())
	}
	return ents, nil, nil
}

// Grants reads the folder's explicit (non-inherited) security entries across all
// three principal-type collections (Groups/Roles/Users — see ClmFolderSecurity's doc)
// and emits a grant per entry that maps cleanly to one of the 5 static tiers. Entries
// that don't (Custom, InheritFromParentFolder, or an unrecognized AccessType) are
// skipped, not approximated — see clmSlugForAccessType. Role entries are also skipped
// when clm_role isn't synced, or when the role is neither shipped nor recorded by its List.
func (f *clmFolderBuilder) Grants(ctx context.Context, folderResource *v2.Resource, attr rs.SyncOpAttrs) ([]*v2.Grant, *rs.SyncOpResults, error) {
	folderID := folderResource.Id.Resource
	storedSecurity, err := session.GetManyJSON[client.ClmFolderSecurity](ctx, attr.Session, []string{folderID}, sessions.WithPrefix(clmFolderSecuritySessionPrefix))
	if err != nil {
		return nil, nil, fmt.Errorf("baton-docusign: reading security for CLM folder %s from the session store: %w", folderID, err)
	}
	security, found := storedSecurity[folderID]
	var annos annotations.Annotations
	if !found {
		// Nothing is stored when List's read returned no security or the release changed mid-sync.
		ctxzap.Extract(ctx).Debug("baton-docusign: CLM folder security not stored by List, reading it", zap.String("folder_id", folderID))
		folder, getAnnos, err := f.client.GetFolder(ctx, folderID, "Security")
		if err != nil {
			return nil, nil, fmt.Errorf("baton-docusign: getting security for CLM folder %s: %w", folderID, err)
		}
		security, annos = clmFolderSecurityOrEmpty(folder), getAnnos
	}

	var grants []*v2.Grant

	for _, entry := range security.Groups {
		slug, ok := clmSlugForAccessType(entry.AccessType)
		if !ok {
			logSkippedFolderSecurityEntry(ctx, clmFolderPrincipalKindGroup, entry.AccessType,
				zap.String("folder_id", folderResource.Id.Resource), zap.String("group_href", entry.Href))
			continue
		}
		principalID := &v2.ResourceId{ResourceType: clmGroupResourceType.Id, Resource: clmIDFromHref(entry.Href)}
		// Per this project's grant-expansion convention: every grant whose principal
		// is a group must carry GrantExpandable so C1 also shows the group's
		// individual members as having access through it.
		grantOpts := []grant.GrantOption{grant.WithAnnotation(v2.GrantExpandable_builder{
			EntitlementIds: []string{fmt.Sprintf("%s:%s:%s", clmGroupResourceType.Id, principalID.Resource, entitlementClmGroupMember)},
		}.Build())}
		grants = append(grants, grant.NewGrant(folderResource, slug, principalID, grantOpts...))
	}

	var roleNames []string
	if f.includeRoles {
		for _, entry := range security.Roles {
			if _, ok := clmSlugForAccessType(entry.AccessType); ok && entry.Item != "" && !clmIsKnownRole(entry.Item) {
				roleNames = append(roleNames, entry.Item)
			}
		}
	}
	// No API fallback: a miss means clm_role List didn't emit the role; that holds while clm_folder has no Get (targeted resyncs run no List).
	// The session store rejects repeated keys.
	slices.Sort(roleNames)
	syncedRoles, err := session.GetManyJSON[bool](ctx, attr.Session, slices.Compact(roleNames), sessions.WithPrefix(clmRoleSessionPrefix))
	if err != nil {
		return nil, nil, fmt.Errorf("baton-docusign: reading synced CLM roles for folder %s: %w", folderResource.Id.Resource, err)
	}

	for _, entry := range security.Roles {
		slug, ok := clmSlugForAccessType(entry.AccessType)
		if !ok {
			logSkippedFolderSecurityEntry(ctx, clmFolderPrincipalKindRole, entry.AccessType,
				zap.String("folder_id", folderResource.Id.Resource), zap.String("role", entry.Item))
			continue
		}
		// Shipped roles need no session-store hit: clm_role List always emits them.
		roleSynced := syncedRoles[entry.Item] || (f.includeRoles && clmIsKnownRole(entry.Item))
		if !roleSynced {
			ctxzap.Extract(ctx).Debug("baton-docusign: skipping CLM folder role-security entry for a role not synced as clm_role",
				zap.String("folder_id", folderResource.Id.Resource), zap.String("role", entry.Item), zap.String("access_type", entry.AccessType),
				zap.String("principal_kind", clmFolderPrincipalKindRole))
			continue
		}
		principalID := &v2.ResourceId{ResourceType: clmRoleResourceType.Id, Resource: entry.Item}
		grantOpts := []grant.GrantOption{grant.WithAnnotation(v2.GrantExpandable_builder{
			EntitlementIds: []string{fmt.Sprintf("%s:%s:%s", clmRoleResourceType.Id, principalID.Resource, clmRoleAssignedTag)},
		}.Build())}
		grants = append(grants, grant.NewGrant(folderResource, slug, principalID, grantOpts...))
	}

	for _, entry := range security.Users {
		slug, ok := clmSlugForAccessType(entry.AccessType)
		if !ok {
			logSkippedFolderSecurityEntry(ctx, clmFolderPrincipalKindUser, entry.AccessType,
				zap.String("folder_id", folderResource.Id.Resource), zap.String("member_href", entry.Href))
			continue
		}
		principalID := &v2.ResourceId{ResourceType: clmMemberResourceType.Id, Resource: clmIDFromHref(entry.Href)}
		grants = append(grants, grant.NewGrant(folderResource, slug, principalID))
	}

	return grants, &rs.SyncOpResults{Annotations: annos}, nil
}

// logSkippedFolderSecurityEntry Debug-logs an unmapped folder-security AccessType.
// Benign values (NoAccess / Inherit) return without logging; Custom logs as an
// unrepresentable active grant. kind is "group"|"role"|"user".
func logSkippedFolderSecurityEntry(ctx context.Context, kind, accessType string, fields ...zap.Field) {
	if clmIsBenignUnmappedAccessType(accessType) {
		// The common steady-state case (NoAccess/InheritFromParentFolder, on every
		// folder of every sync) — return before this function's own append/log call.
		// The caller's fields are already built by this point regardless.
		return
	}
	fields = append(fields, zap.String("principal_kind", kind), zap.String("access_type", accessType))
	if accessType == client.ClmAccessTypeCustom {
		ctxzap.Extract(ctx).Debug(
			"baton-docusign: skipping CLM folder security entry with an unrepresentable Custom AccessType — a real, active grant C1 won't see",
			fields...)
		return
	}
	ctxzap.Extract(ctx).Debug(
		"baton-docusign: skipping CLM folder security entry with an unmapped AccessType",
		fields...)
}

// Grant sets a folder-security entry for the principal at the entitlement's tier.
// Read-before-write: fetches the folder's current complete security state, modifies
// only the one entry belonging to this principal (in whichever of Groups/Roles/Users
// it belongs to), and sends the complete state back — see clmFolderSecurityToWrite and
// PatchFolderSecurity's doc for why sending only the changed entry isn't safe. Uses
// GetFolderFresh, which keeps a 404 as NotFound.
func (f *clmFolderBuilder) Grant(ctx context.Context, principal *v2.Resource, ent *v2.Entitlement) ([]*v2.Grant, annotations.Annotations, error) {
	accessType, ok := clmAccessTypeForSlug(ent.Slug)
	if !ok {
		return nil, nil, status.Errorf(codes.InvalidArgument, "baton-docusign: unknown CLM folder entitlement slug %q", ent.Slug)
	}
	folderID := ent.Resource.Id.Resource

	// Same guard as Revoke, and for the same reason: the group/member branches below are
	// only incidentally covered by clmPreferredHref's own empty-id check, but the role
	// branch compares principal.Id.Resource to Item by exact string with nothing else
	// upstream to reject an empty value — this catches all three uniformly.
	if principal.Id.Resource == "" {
		return nil, nil, status.Errorf(codes.InvalidArgument, "baton-docusign: granting CLM folder security: principal missing native ID")
	}
	// folderID has the same theoretical gap: parseIntoClmFolderResource derives it via
	// clmIDFromHref(folder.Href) with no non-empty check, so an empty Href would produce
	// a folder resource with an empty ID. An empty folderID here would hit the
	// collection-root path (buildClmClientURL's "/v2/%s/folders/%s" with an empty last
	// segment) instead of failing clearly client-side.
	if folderID == "" {
		return nil, nil, status.Errorf(codes.InvalidArgument, "baton-docusign: granting CLM folder security: folder missing native ID")
	}

	folder, getAnnos, err := f.client.GetFolderFresh(ctx, folderID, "Security")
	if err != nil {
		return nil, getAnnos, fmt.Errorf("baton-docusign: getting security for CLM folder %s: %w", folderID, err)
	}
	write := clmFolderSecurityToWrite(clmFolderSecurityOrEmpty(folder))

	switch principal.Id.ResourceType {
	case clmGroupResourceType.Id:
		// Prefer a real, server-issued Href already on hand over one derived from the
		// discovered CLM base URL — see clmPreferredHref's doc. The principal's own
		// profile href (parseIntoClmGroupResource still populates it for display) comes
		// first: it's this exact group's own recorded Href, not a sibling's to derive
		// from, so it's the most direct sample available when the resource happens to
		// carry one — only ever a sample, never required, so an identity-only principal
		// (no profile at all) still falls through to the other-entries/fallback path
		// unchanged.
		groupSampleHrefs := clmSampleHrefsFrom(principal, write.Groups, func(e client.ClmGroupSecurityEntry) string { return e.Href })
		groupHref, err := clmPreferredHref(ctx, principal.Id.Resource, groupSampleHrefs, func() (string, error) {
			return f.client.GroupHref(ctx, principal.Id.Resource)
		})
		if err != nil {
			return nil, getAnnos, fmt.Errorf("baton-docusign: resolving href for CLM group %s: %w", principal.Id.Resource, err)
		}
		if i := clmFindGroupSecurityIndex(write.Groups, groupHref); i >= 0 {
			if slug, ok := clmSlugForAccessType(write.Groups[i].AccessType); ok && slug == ent.Slug {
				return nil, annotations.New(&v2.GrantAlreadyExists{}), nil
			}
			write.Groups[i].AccessType = accessType
		} else {
			write.Groups = append(write.Groups, client.ClmGroupSecurityEntry{AccessType: accessType, Href: groupHref})
		}
	case clmRoleResourceType.Id:
		roleName := principal.Id.Resource
		if i := clmFindRoleSecurityIndex(write.Roles, roleName); i >= 0 {
			if slug, ok := clmSlugForAccessType(write.Roles[i].AccessType); ok && slug == ent.Slug {
				return nil, annotations.New(&v2.GrantAlreadyExists{}), nil
			}
			write.Roles[i].AccessType = accessType
		} else {
			write.Roles = append(write.Roles, client.ClmRoleSecurityEntry{AccessType: accessType, Item: roleName})
		}
	case clmMemberResourceType.Id:
		// Same rationale as the group case above.
		userSampleHrefs := clmSampleHrefsFrom(principal, write.Users, func(e client.ClmUserSecurityEntry) string { return e.Href })
		memberHref, err := clmPreferredHref(ctx, principal.Id.Resource, userSampleHrefs, func() (string, error) {
			return f.client.MemberHref(ctx, principal.Id.Resource)
		})
		if err != nil {
			return nil, getAnnos, fmt.Errorf("baton-docusign: resolving href for CLM member %s: %w", principal.Id.Resource, err)
		}
		if i := clmFindUserSecurityIndex(write.Users, memberHref); i >= 0 {
			if slug, ok := clmSlugForAccessType(write.Users[i].AccessType); ok && slug == ent.Slug {
				return nil, annotations.New(&v2.GrantAlreadyExists{}), nil
			}
			write.Users[i].AccessType = accessType
		} else {
			write.Users = append(write.Users, client.ClmUserSecurityEntry{AccessType: accessType, Href: memberHref})
		}
	default:
		return nil, getAnnos, status.Errorf(codes.InvalidArgument, "baton-docusign: invalid principal type for CLM folder security: %s", principal.Id.ResourceType)
	}

	patchAnnos, err := f.client.PatchFolderSecurity(ctx, folderID, write)
	if err != nil {
		return nil, patchAnnos, fmt.Errorf("baton-docusign: granting CLM folder security: %w", err)
	}

	return nil, patchAnnos, nil
}

// clmFolderSecurityOrEmpty returns the folder's security, or no entries when the response didn't include it.
func clmFolderSecurityOrEmpty(folder *client.ClmFolder) client.ClmFolderSecurity {
	if folder.Security == nil {
		return client.ClmFolderSecurity{}
	}
	return *folder.Security
}

// clmFolderSecurityToWrite converts a folder's read-side security (see ClmFolderSecurity)
// into the shape Grant/Revoke send back to PatchFolderSecurity, taking a defensive copy of
// each collection so callers can mutate the result without aliasing the original read.
func clmFolderSecurityToWrite(sec client.ClmFolderSecurity) client.ClmFolderSecurityWrite {
	groups := make([]client.ClmGroupSecurityEntry, len(sec.Groups))
	copy(groups, sec.Groups)
	roles := make([]client.ClmRoleSecurityEntry, len(sec.Roles))
	copy(roles, sec.Roles)
	users := make([]client.ClmUserSecurityEntry, len(sec.Users))
	copy(users, sec.Users)
	return client.ClmFolderSecurityWrite{Groups: groups, Roles: roles, Users: users}
}

// clmFindSecurityIndexByHref returns the index of the entry whose Href identifies
// targetHref (compared via clmIDFromHref, since the read-side Href shape isn't
// guaranteed to match exactly — see client.GroupHref/MemberHref), or -1 if not found.
// Shared by clmFindGroupSecurityIndex and clmFindUserSecurityIndex, which differ only in
// entry type.
func clmFindSecurityIndexByHref[T any](entries []T, hrefOf func(T) string, targetHref string) int {
	targetID := clmIDFromHref(targetHref)
	for i, e := range entries {
		if clmIDFromHref(hrefOf(e)) == targetID {
			return i
		}
	}
	return -1
}

func clmFindGroupSecurityIndex(entries []client.ClmGroupSecurityEntry, groupHref string) int {
	return clmFindSecurityIndexByHref(entries, func(e client.ClmGroupSecurityEntry) string { return e.Href }, groupHref)
}

// clmFindRoleSecurityIndex returns the index of the entry for roleName, or -1 if not
// found. Roles are compared by exact name, not clmIDFromHref — a role's Item is
// already the bare name, never a Href.
func clmFindRoleSecurityIndex(entries []client.ClmRoleSecurityEntry, roleName string) int {
	for i, e := range entries {
		if e.Item == roleName {
			return i
		}
	}
	return -1
}

func clmFindUserSecurityIndex(entries []client.ClmUserSecurityEntry, memberHref string) int {
	return clmFindSecurityIndexByHref(entries, func(e client.ClmUserSecurityEntry) string { return e.Href }, memberHref)
}

// Revoke sets the principal's folder-security entry to NoAccess (not removed — same
// read-modify-write pattern as Grant) — same endpoint as Grant, no Put round-trip
// needed.
func (f *clmFolderBuilder) Revoke(ctx context.Context, grantObj *v2.Grant) (annotations.Annotations, error) {
	folderID := grantObj.Entitlement.Resource.Id.Resource
	principal := grantObj.Principal

	// Guards all three branches below in one place: clmFindGroupSecurityIndex and
	// clmFindUserSecurityIndex reduce an empty ID to "" via clmIDFromHref, which would
	// match any security entry whose Href is empty or ends in a trailing slash; the role
	// branch compares principal.Id.Resource to Item by exact string, so an empty ID would
	// just as wrongly match an entry with an empty Item. Grant carries the identical
	// guard for the identical reason — keep the two in sync.
	if principal.Id.Resource == "" {
		return nil, status.Errorf(codes.InvalidArgument, "baton-docusign: revoking CLM folder security: principal missing native ID")
	}
	// Same reasoning as Grant's identical guard: an empty folderID would hit the CLM
	// API's folders collection root instead of failing clearly client-side.
	if folderID == "" {
		return nil, status.Errorf(codes.InvalidArgument, "baton-docusign: revoking CLM folder security: folder missing native ID")
	}

	folder, getAnnos, err := f.client.GetFolderFresh(ctx, folderID, "Security")
	if err != nil {
		return getAnnos, fmt.Errorf("baton-docusign: getting security for CLM folder %s: %w", folderID, err)
	}
	write := clmFolderSecurityToWrite(clmFolderSecurityOrEmpty(folder))

	switch principal.Id.ResourceType {
	case clmGroupResourceType.Id:
		// No need to build a real Href via client.GroupHref here: clmFindGroupSecurityIndex
		// only ever compares by clmIDFromHref, so principal.Id.Resource (already a bare ID)
		// works directly and this skips a needless ensureClmReady round trip.
		i := clmFindGroupSecurityIndex(write.Groups, principal.Id.Resource)
		if i < 0 || write.Groups[i].AccessType == client.ClmAccessTypeNoAccess {
			return annotations.New(&v2.GrantAlreadyRevoked{}), nil
		}
		write.Groups[i].AccessType = client.ClmAccessTypeNoAccess
	case clmRoleResourceType.Id:
		roleName := principal.Id.Resource
		i := clmFindRoleSecurityIndex(write.Roles, roleName)
		if i < 0 || write.Roles[i].AccessType == client.ClmAccessTypeNoAccess {
			return annotations.New(&v2.GrantAlreadyRevoked{}), nil
		}
		write.Roles[i].AccessType = client.ClmAccessTypeNoAccess
	case clmMemberResourceType.Id:
		// Same reasoning as the group case above: clmFindUserSecurityIndex only compares
		// by clmIDFromHref, so no need to build a real Href via client.MemberHref.
		i := clmFindUserSecurityIndex(write.Users, principal.Id.Resource)
		if i < 0 || write.Users[i].AccessType == client.ClmAccessTypeNoAccess {
			return annotations.New(&v2.GrantAlreadyRevoked{}), nil
		}
		write.Users[i].AccessType = client.ClmAccessTypeNoAccess
	default:
		return getAnnos, status.Errorf(codes.InvalidArgument, "baton-docusign: invalid principal type for CLM folder security: %s", principal.Id.ResourceType)
	}

	patchAnnos, err := f.client.PatchFolderSecurity(ctx, folderID, write)
	if err != nil {
		return patchAnnos, fmt.Errorf("baton-docusign: revoking CLM folder security: %w", err)
	}

	return patchAnnos, nil
}

// normalizeClmFolderIDs trims, sorts and dedupes the IDs; listConfiguredFolder's page token depends on that order.
func normalizeClmFolderIDs(folderIDs []string) []string {
	var normalized []string
	for _, folderID := range folderIDs {
		if trimmed := strings.TrimSpace(folderID); trimmed != "" {
			normalized = append(normalized, trimmed)
		}
	}
	slices.Sort(normalized)
	return slices.Compact(normalized)
}

func newClmFolderBuilder(c *client.Client, includeRoles bool, folderIDs []string) *clmFolderBuilder {
	return &clmFolderBuilder{
		resourceType: clmFolderResourceType,
		client:       c,
		includeRoles: includeRoles,
		folderIDs:    normalizeClmFolderIDs(folderIDs),
	}
}

func parseIntoClmFolderResource(folder *client.ClmFolder, parentResourceID *v2.ResourceId) (*v2.Resource, error) {
	folderResource, err := rs.NewResource(
		folder.Name,
		clmFolderResourceType,
		clmIDFromHref(folder.Href),
		rs.WithParentResourceID(parentResourceID),
		rs.WithAnnotation(&v2.ChildResourceType{ResourceTypeId: clmFolderResourceType.Id}),
	)
	if err != nil {
		return nil, fmt.Errorf("baton-docusign: failed to build CLM folder resource: %w", err)
	}
	return folderResource, nil
}

// clmAccessTypeForSlug maps a static entitlement slug back to its CLM AccessType.
func clmAccessTypeForSlug(slug string) (string, bool) {
	for _, fe := range clmFolderEntitlements {
		if fe.slug == slug {
			return fe.accessType, true
		}
	}
	return "", false
}

// clmSlugForAccessType determines which (if any) of the 5 static entitlement slugs an
// AccessType value corresponds to. Every folder-security entry (Group, Role, or User)
// carries AccessType directly.
func clmSlugForAccessType(accessType string) (string, bool) {
	for _, fe := range clmFolderEntitlements {
		if fe.accessType == accessType {
			return fe.slug, true
		}
	}
	return "", false
}

// clmIsBenignUnmappedAccessType is true for NoAccess and InheritFromParentFolder —
// inert AccessTypes Grants() skips without logging. Custom is not benign.
func clmIsBenignUnmappedAccessType(accessType string) bool {
	switch accessType {
	case client.ClmAccessTypeNoAccess, client.ClmAccessTypeInherit:
		return true
	default:
		return false
	}
}

// clmIsKnownRole reports whether name is one of client.ClmRoles, which clm_role List always syncs.
func clmIsKnownRole(name string) bool {
	for _, role := range client.ClmRoles {
		if role.Name == name {
			return true
		}
	}
	return false
}
