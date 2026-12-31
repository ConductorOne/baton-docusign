package connector

import (
	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
)

// PermissionProfileResourceTypeID is the resource type ID for permission profiles.
// Exported so other packages (e.g. connector.go) can check whether it is
// selected for sync via cli.ConnectorOpts.WillSyncResourceType without
// depending on an unexported literal drifting out of sync.
const PermissionProfileResourceTypeID = "permission_profile"

var (
	userResourceType = &v2.ResourceType{
		Id:          "user",
		DisplayName: "User",
		Traits:      []v2.ResourceType_Trait{v2.ResourceType_TRAIT_USER},
	}

	groupResourceType = &v2.ResourceType{
		Id:          "group",
		DisplayName: "Group",
		Traits:      []v2.ResourceType_Trait{v2.ResourceType_TRAIT_GROUP},
	}

	permissionProfilesResourceType = &v2.ResourceType{
		Id:          PermissionProfileResourceTypeID,
		DisplayName: "Permission Profile",
	}

	// signingGroupResourceType is registered only when includeSigningGroups is set (see
	// connector.go's ResourceSyncers) — unlike the CLM types below, which are always
	// registered and rely on OptInRequired alone. That means ListResourceTypes()
	// advertises a different set depending on the flag; see
	// TestResourceSyncers_SigningGroupRegistrationFollowsFlag for the tradeoff this
	// carries.
	signingGroupResourceType = &v2.ResourceType{
		Id:          "signing_group",
		DisplayName: "Signing Group",
		Traits:      []v2.ResourceType_Trait{v2.ResourceType_TRAIT_GROUP},
		Annotations: annotations.New(&v2.OptInRequired{}),
	}

	// CLM (Contract Lifecycle Management) resource types. CLM is a separate DocuSign
	// product/API surface from eSignature above. &v2.OptInRequired{} keeps these out of
	// a customer's sync until explicitly enabled; once enabled, Connector.Validate()
	// fails the sync loudly, up front, if the account can't actually reach CLM — see
	// that method's doc comment in connector.go.

	// clmMemberResourceType is CLM's own principal object. Deliberately NOT reusing
	// userResourceType's id ("user") — the CLM Members API is a distinct upstream
	// object, and 1:1 identity with the eSignature user could not be confirmed.
	//
	// Carries ChildResourceType(clm_workflow_queue): workflow-queue membership is
	// discovered per-member (GetMemberWorkflowQueues), not via any list-all endpoint,
	// so clm_workflow_queue is modeled as this type's child — see clm_workflow_queues.go
	// and parseIntoClmMemberResource in clm_members.go for how the annotation is stamped
	// on each synced member instance.
	clmMemberResourceType = &v2.ResourceType{
		Id:          "clm_member",
		DisplayName: "CLM Member",
		Traits:      []v2.ResourceType_Trait{v2.ResourceType_TRAIT_USER},
		Annotations: annotations.New(&v2.OptInRequired{}, &v2.ChildResourceType{ResourceTypeId: clmWorkflowQueueResourceType.Id}),
	}

	// clmRoleResourceType is the documented CLM roles plus every role a member holds; CLM has no roles endpoint.
	clmRoleResourceType = &v2.ResourceType{
		Id:          "clm_role",
		DisplayName: "CLM Role",
		Traits:      []v2.ResourceType_Trait{v2.ResourceType_TRAIT_ROLE},
		Annotations: annotations.New(&v2.OptInRequired{}, &v2.SkipEntitlements{}, &v2.TypeScopedGrants{}),
	}

	// clmGroupResourceType is a distinct upstream object from groupResourceType
	// ("group", eSignature) — deliberately not reusing that id. Uses
	// StaticEntitlementSyncerV2 since every CLM group shares the same single "member"
	// entitlement (see clm_groups.go's StaticEntitlements) — SkipEntitlements is
	// required for the SDK to skip calling Entitlements() per resource.
	clmGroupResourceType = &v2.ResourceType{
		Id:          "clm_group",
		DisplayName: "CLM Group",
		Traits:      []v2.ResourceType_Trait{v2.ResourceType_TRAIT_GROUP},
		Annotations: annotations.New(&v2.SkipEntitlements{}, &v2.OptInRequired{}),
	}

	// clmPermissionSetResourceType is read-only for GRANTS — no assignment endpoint
	// exists anywhere in the CLM API. Entitlements still sync normally (mirrors
	// permissionProfilesResourceType's precedent, which also carries no skip
	// annotation) — only Grants() returns nil.
	clmPermissionSetResourceType = &v2.ResourceType{
		Id:          "clm_permission_set",
		DisplayName: "CLM Permission Set",
		Traits:      []v2.ResourceType_Trait{v2.ResourceType_TRAIT_ROLE},
		Annotations: annotations.New(&v2.OptInRequired{}),
	}

	// clmFolderResourceType represents CLM folders and their security assignments
	// (folder security is modeled as this resource type's Entitlements/Grants). Folders
	// nest, so the type is its own ChildResourceType, like each folder the tree walk lists.
	clmFolderResourceType = &v2.ResourceType{
		Id:          "clm_folder",
		DisplayName: "CLM Folder",
		Annotations: annotations.New(&v2.SkipEntitlements{}, &v2.OptInRequired{}, &v2.ChildResourceType{ResourceTypeId: "clm_folder"}),
	}

	// clmWorkflowQueueResourceType represents the CLM API's WorkflowQueue object — see
	// pkg/connector/clm_workflow_queues.go for why this is read-only (no membership
	// grant/revoke endpoint exists, only work-item assign/unassign, which this connector
	// doesn't sync) and for the unconfirmed "is this the same thing as the CLM admin
	// console's 'Task Groups'?" naming question. Uses StaticEntitlementSyncerV2 for the
	// same reason clm_group does: every queue shares the same single "member"
	// entitlement. Synced as clmMemberResourceType's ChildResourceType (see that type's
	// doc) rather than independently — CLM's API only exposes queue membership per
	// member (GetMemberWorkflowQueues), not a list-all-queues endpoint.
	clmWorkflowQueueResourceType = &v2.ResourceType{
		Id:          "clm_workflow_queue",
		DisplayName: "CLM Workflow Queue",
		Traits:      []v2.ResourceType_Trait{v2.ResourceType_TRAIT_GROUP},
		Annotations: annotations.New(&v2.SkipEntitlements{}, &v2.OptInRequired{}),
	}
)
