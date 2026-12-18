package clmtest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/conductorone/baton-docusign/pkg/client"
)

// idFromHref extracts the trailing path segment of a Href — see client.IDFromHref's doc.
func idFromHref(href string) string {
	return client.IDFromHref(href)
}

// Doc URL: https://developers.docusign.com/docs/clm-api/reference/objects/folders/get/
// expand is a comma-separated list: Security adds the folder's security, Folders the first page
// (clmExpandedFoldersLimit) of its subfolders.
func (s *Server) handleGetFolder(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.folderReadQueries = append(s.folderReadQueries, r.URL.RawQuery)

	id := r.PathValue("id")
	f, ok := s.folders[id]
	if !ok {
		writeNotFound(w)
		return
	}

	expand := strings.Split(r.URL.Query().Get("expand"), ",")
	expandsSecurity := slices.Contains(expand, "Security")
	expandsFolders := slices.Contains(expand, "Folders")
	if (expandsSecurity || expandsFolders) && s.expandedReadNotFoundFolderIDs[id] {
		writeNotFound(w)
		return
	}
	if !expandsSecurity && !expandsFolders && s.plainReadFailsFolderIDs[id] {
		writeClmError(w, http.StatusInternalServerError, 0, "forced plain folder read failure")
		return
	}

	out := *f
	if !expandsSecurity {
		out.Security = client.ClmFolderSecurity{}
	}
	if expandsFolders {
		childIDs := s.folderChildren[id]
		firstPageEnd := min(clmExpandedFoldersLimit, len(childIDs))
		out.Folders = client.ClmFolderPage{
			ClmPage: client.ClmPage{Limit: clmExpandedFoldersLimit, Total: len(childIDs)},
			Items:   s.childFolderItems(childIDs[:firstPageEnd]),
		}
		if firstPageEnd < len(childIDs) {
			out.Folders.Next = fmt.Sprintf("%s/v2/%s/folders/%s/folders?pageSortParams.offset=%d&pageSortParams.limit=%d", s.baseURL, AccountID, id, firstPageEnd, clmExpandedFoldersLimit)
		}
		if s.expandedFoldersOmit == ExpandedFoldersOmitTotal {
			out.Folders.Total = 0
		}
		if s.expandedFoldersOmit == ExpandedFoldersOmitCollection {
			out.Folders = client.ClmFolderPage{}
		}
	}
	writeJSON(w, out)
}

// childFolderItems returns the folders with the given IDs the way a folder list shows them, without Security.
func (s *Server) childFolderItems(childIDs []string) []*client.ClmFolder {
	items := make([]*client.ClmFolder, 0, len(childIDs))
	for _, childID := range childIDs {
		child := *s.folders[childID]
		child.Security = client.ClmFolderSecurity{}
		items = append(items, &child)
	}
	return items
}

// Doc URL: https://developers.docusign.com/docs/clm-api/reference/objects/folders/getbysystemtype/
// Resolves the type through systemFolderIDs; an unknown type is a 404 with ErrorCode 108.
func (s *Server) handleGetSystemFolder(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	systemFolderType := r.URL.Query().Get("systemFolder")
	if forced, ok := s.forcedSystemFolderErrors[systemFolderType]; ok {
		writeClmError(w, forced.status, forced.errorCode, "forced system folder error")
		return
	}

	folderID, ok := s.systemFolderIDs[systemFolderType]
	systemFolder, found := s.folders[folderID]
	if !ok || !found {
		writeClmError(w, http.StatusNotFound, 108, "Invalid System Folder")
		return
	}

	out := *systemFolder
	out.Security = client.ClmFolderSecurity{}
	if !slices.Contains(strings.Split(r.URL.Query().Get("expand"), ","), "ParentFolder") {
		out.ParentFolder = nil
	}
	writeJSON(w, out)
}

// Doc URL: https://developers.docusign.com/docs/clm-api/reference/objects/folders/getchildfolders/
func (s *Server) handleListChildFolders(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.childFolderRequests++

	id := r.PathValue("id")
	if forced, ok := s.forcedChildFoldersErrors[id]; ok {
		writeClmError(w, forced.status, forced.errorCode, "forced child folders error")
		return
	}
	if _, ok := s.folders[id]; !ok {
		writeNotFound(w)
		return
	}

	page, meta := pageSlice(r, s.folderChildren[id])
	writeJSON(w, client.ClmFolderPage{ClmPage: meta, Items: s.childFolderItems(page)})
}

// Doc URL: https://developers.docusign.com/docs/clm-api/reference/tasks/changesecuritytasks/post/
// Simulates PatchFolderSecurity's endpoint (ChangeSecurityTasks), not the generic Folders
// PATCH, which ignores a Security payload. CLM doesn't document merge vs replace, so the mock
// replaces the whole Security list: a Grant/Revoke that sends only one entry drops the others.
func (s *Server) handleCreateChangeSecurityTask(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// Reject an explicit empty-string AccessType before the normal decode: Go's
	// encoding/json can't otherwise distinguish "AccessType key present but empty"
	// from "key absent," and every *SecurityEntry's AccessType omitempty tag means a
	// real client should never produce the former — decoding into a raw
	// representation here is the only way this mock can actually catch a regression
	// to sending it, across all three of Groups/Roles/Users.
	var rawBody struct {
		Folder struct {
			Security struct {
				Groups []map[string]any `json:"Groups"`
				Roles  []map[string]any `json:"Roles"`
				Users  []map[string]any `json:"Users"`
			} `json:"Security"`
		} `json:"Folder"`
	}
	if json.Unmarshal(bodyBytes, &rawBody) == nil {
		for _, entries := range [][]map[string]any{rawBody.Folder.Security.Groups, rawBody.Folder.Security.Roles, rawBody.Folder.Security.Users} {
			for _, entry := range entries {
				if v, present := entry["AccessType"]; present {
					if str, ok := v.(string); ok && str == "" {
						w.WriteHeader(http.StatusBadRequest)
						_ = json.NewEncoder(w).Encode(client.ClmErrorResponse{})
						return
					}
				}
			}
		}
	}

	var body client.ClmChangeSecurityTaskRequest
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	folderID := idFromHref(body.Folder.Href)
	f, ok := s.folders[folderID]
	if !ok {
		writeNotFound(w)
		return
	}

	f.Security = client.ClmFolderSecurity{
		Groups: body.Folder.Security.Groups,
		Roles:  body.Folder.Security.Roles,
		Users:  body.Folder.Security.Users,
	}

	s.nextChangeSecurityTaskID++
	taskHref := fmt.Sprintf("%s/v2/%s/changesecuritytasks/%d", s.baseURL, AccountID, s.nextChangeSecurityTaskID)
	if s.changeSecurityTaskHrefOverride != "" {
		taskHref = s.changeSecurityTaskHrefOverride
	}
	status := client.ClmChangeSecurityStatusSuccess
	if s.pendingChangeSecurityPolls > 0 {
		status = client.ClmChangeSecurityStatusWaiting
	}
	writeJSON(w, client.ClmChangeSecurityTaskResponse{Href: taskHref, Status: status})
}

// Doc URL: https://developers.docusign.com/docs/clm-api/reference/tasks/changesecuritytasks/get/
func (s *Server) handlePollChangeSecurityTask(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	taskID := r.PathValue("id")
	taskHref := fmt.Sprintf("%s/v2/%s/changesecuritytasks/%s", s.baseURL, AccountID, taskID)

	if s.pendingChangeSecurityPolls > 0 {
		s.pendingChangeSecurityPolls--
		writeJSON(w, client.ClmChangeSecurityTaskResponse{Href: taskHref, Status: client.ClmChangeSecurityStatusWaiting})
		return
	}

	writeJSON(w, client.ClmChangeSecurityTaskResponse{Href: taskHref, Status: client.ClmChangeSecurityStatusSuccess})
}

// Doc URL: https://developers.docusign.com/docs/clm-api/reference/objects/groups/
func (s *Server) handleListGroups(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	page, meta := pageSlice(r, s.groupOrder)
	items := make([]client.ClmGroup, 0, len(page))
	for _, id := range page {
		items = append(items, *s.groups[id])
	}
	writeJSON(w, client.ClmGroupPage{ClmPage: meta, Items: items})
}

// Doc URL: https://developers.docusign.com/docs/clm-api/reference/objects/groups/getusers/
func (s *Server) handleGroupMembers(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id := r.PathValue("id")
	if _, ok := s.groups[id]; !ok {
		writeNotFound(w)
		return
	}

	memberIDs := s.groupMembers[id]
	page, meta := pageSlice(r, memberIDs)
	items := make([]client.ClmMember, 0, len(page))
	for _, mid := range page {
		items = append(items, *s.members[mid])
	}
	writeJSON(w, client.ClmMemberPage{ClmPage: meta, Items: items})
}

// Doc URL: https://developers.docusign.com/docs/clm-api/reference/objects/members/
func (s *Server) handleListMembers(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.forcedListMembersStatus != 0 {
		w.WriteHeader(s.forcedListMembersStatus)
		_ = json.NewEncoder(w).Encode(client.ClmErrorResponse{})
		return
	}

	page, meta := pageSlice(r, s.memberOrder)
	items := make([]client.ClmMember, 0, len(page))
	for _, id := range page {
		items = append(items, *s.members[id])
	}
	writeJSON(w, client.ClmMemberPage{ClmPage: meta, Items: items})
}

// Doc URL: https://developers.docusign.com/docs/clm-api/reference/objects/members/ (GetGroups).
func (s *Server) handleMemberGroups(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.memberGroupsRequests++

	id := r.PathValue("id")
	if _, ok := s.members[id]; !ok {
		writeNotFound(w)
		return
	}

	groupIDs := s.memberGroups[id]
	page, meta := pageSlice(r, groupIDs)
	items := make([]client.ClmGroup, 0, len(page))
	for _, gid := range page {
		items = append(items, *s.groups[gid])
	}
	writeJSON(w, client.ClmGroupPage{ClmPage: meta, Items: items})
}

// handleMemberWorkflowQueues serves GET .../members/{id}/workflowqueues — documented
// but unexercised, no live CLM tenant confirmed this shape. Seed-only, no write
// endpoint: unlike memberGroups, memberWorkflowQueues is never mutated by a handler.
func (s *Server) handleMemberWorkflowQueues(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.memberWorkflowQueuesRequests++

	id := r.PathValue("id")
	if forcedStatus, ok := s.forcedMemberWorkflowQueuesStatus[id]; ok {
		w.WriteHeader(forcedStatus)
		_ = json.NewEncoder(w).Encode(client.ClmErrorResponse{})
		return
	}
	if _, ok := s.members[id]; !ok {
		writeNotFound(w)
		return
	}

	queueIDs := s.memberWorkflowQueues[id]
	if len(queueIDs) == 0 {
		// Mirrors the 404 + ErrorCode 104 a production sync got from CLM for members in
		// no workflow task group, instead of an empty page.
		writeClmError(w, http.StatusNotFound, 104, "Workflow task groups not found or you do not have access")
		return
	}
	page, meta := pageSlice(r, queueIDs)
	items := make([]client.ClmWorkflowQueue, 0, len(page))
	for _, qid := range page {
		items = append(items, *s.workflowQueues[qid])
	}
	writeJSON(w, client.ClmWorkflowQueuePage{ClmPage: meta, Items: items})
}

// Doc URL: https://developers.docusign.com/docs/clm-api/reference/objects/members/patch/
// Additive/merge: adds any group in the request the member isn't already in.
func (s *Server) handlePatchMember(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id := r.PathValue("id")
	m, ok := s.members[id]
	if !ok {
		writeNotFound(w)
		return
	}

	var body client.ClmMemberGroupsPatch
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	hrefs := make([]string, 0, len(body.Groups.Items))
	for _, g := range body.Groups.Items {
		hrefs = append(hrefs, g.Href)
		gid := idFromHref(g.Href)
		if !containsString(s.memberGroups[id], gid) {
			s.memberGroups[id] = append(s.memberGroups[id], gid)
			s.groupMembers[gid] = append(s.groupMembers[gid], id)
		}
	}
	s.lastPatchedMemberGroupHrefs[id] = hrefs

	writeJSON(w, *m)
}

// Doc URL: https://developers.docusign.com/docs/clm-api/reference/objects/members/put/
// Full-replace: the member ends up in exactly the groups listed in the request.
func (s *Server) handlePutMember(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id := r.PathValue("id")
	m, ok := s.members[id]
	if !ok {
		writeNotFound(w)
		return
	}

	var body client.ClmMemberGroupsPatch
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	newGroupIDs := make([]string, 0, len(body.Groups.Items))
	for _, g := range body.Groups.Items {
		newGroupIDs = append(newGroupIDs, idFromHref(g.Href))
	}

	// Remove this member from groups it's leaving.
	for _, oldGid := range s.memberGroups[id] {
		if !containsString(newGroupIDs, oldGid) {
			s.groupMembers[oldGid] = removeString(s.groupMembers[oldGid], id)
		}
	}
	// Add this member to groups it's newly in.
	for _, newGid := range newGroupIDs {
		if !containsString(s.groupMembers[newGid], id) {
			s.groupMembers[newGid] = append(s.groupMembers[newGid], id)
		}
	}

	s.memberGroups[id] = newGroupIDs

	writeJSON(w, *m)
}

// Doc URL: https://developers.docusign.com/docs/clm-api/reference/objects/permissionsets/
func (s *Server) handleListPermissionSets(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	page, meta := pageSlice(r, s.permissionSetOrder)
	items := make([]client.ClmPermissionSet, 0, len(page))
	for _, id := range page {
		items = append(items, *s.permissionSets[id])
	}
	writeJSON(w, client.ClmPermissionSetPage{ClmPage: meta, Items: items})
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func removeString(list []string, s string) []string {
	out := make([]string, 0, len(list))
	for _, v := range list {
		if v != s {
			out = append(out, v)
		}
	}
	return out
}
