package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/calvinchengx/fabric-emulator/internal/auth"
	"github.com/calvinchengx/fabric-emulator/internal/store"
)

func (a *API) listItems(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	wid := r.PathValue("wid")
	if _, _, ok := a.requireRole(w, wid, p, store.RoleViewer); !ok {
		return
	}
	items, err := a.Store.ListItems(wid, r.URL.Query().Get("type"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	if items == nil {
		items = []*store.Item{}
	}
	writePage(a, w, r, items)
}

// createItem: without a definition it completes synchronously (201, like the
// real API); with a definition it is a long-running operation (202 → poll →
// result), which is what fabric-cicd and git tooling exercise.
func (a *API) createItem(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	wid := r.PathValue("wid")
	if _, _, ok := a.requireRole(w, wid, p, store.RoleContributor); !ok {
		return
	}
	var body struct {
		DisplayName string `json:"displayName"`
		Type        string `json:"type"`
		Description string `json:"description"`
		// Workspace folder to create the item in; omitted means the root.
		// fabric-cicd sends this when the repository nests items in folders.
		FolderID   string `json:"folderId"`
		Definition *struct {
			Parts []store.DefinitionPart `json:"parts"`
		} `json:"definition"`
		// creationPayload carries per-type creation settings — a KQL
		// Database's parentEventhouseItemId / databaseType, for instance
		// (fabric-docs real-time-intelligence/eventhouse-deploy-with-fabric-api.md).
		CreationPayload map[string]any `json:"creationPayload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
		strings.TrimSpace(body.DisplayName) == "" || strings.TrimSpace(body.Type) == "" {
		writeErr(w, http.StatusBadRequest, "InvalidRequest", "displayName and type are required.")
		return
	}
	// Real Fabric rejects a type outside the documented ItemType enumeration
	// with InvalidItemType. Matching is case-insensitive and the canonical
	// spelling is stored, so `notebook` and `Notebook` stay one type.
	itemType, known := store.CanonicalItemType(body.Type)
	if !known {
		writeErr(w, http.StatusBadRequest, "InvalidItemType", "Invalid item type.")
		return
	}
	body.Type = itemType
	if taken, err := a.Store.ItemNameTaken(wid, body.DisplayName, body.Type, ""); err != nil {
		writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	} else if taken {
		writeErr(w, http.StatusConflict, "ItemDisplayNameAlreadyInUse",
			"An item of this type with this display name already exists in the workspace.")
		return
	}
	// A name freed by a DELETE is not free yet on a tenant. Same 409 as above
	// and a different errorCode, which is the whole point: one is a conflict
	// with something that exists and the other is a wait. `isRetriable: true`
	// is what a client should branch on, and a client that treats both as
	// fatal gives up on the one that would have succeeded seconds later.
	if free := a.Store.NameReservedUntil(wid, body.Type, body.DisplayName, a.NameReservation); !free.IsZero() {
		// %q, where the tenant's own message uses single quotes. A deliberate
		// one-character divergence: interpolating a caller-chosen display name
		// between quotes is `go/unsafe-quoting`, and while nothing is injectable
		// HERE (encoding/json escapes the value on the way out), a client that
		// parses the name back out of the message is fooled by a name containing
		// a quote. This PR's own argument is that `isRetriable` is the field to
		// branch on, not the prose — so the prose is the cheap thing to make
		// unambiguous, and %q escapes rather than truncates.
		writeRetriableErr(w, http.StatusConflict, "ItemDisplayNameNotAvailableYet",
			fmt.Sprintf("Requested %q is not available yet and is expected to become "+
				"available in the upcoming minutes.", body.DisplayName))
		return
	}
	it := &store.Item{WorkspaceID: wid, Type: body.Type, DisplayName: body.DisplayName,
		Description: body.Description, FolderID: strings.TrimSpace(body.FolderID)}
	var parts []store.DefinitionPart
	if body.Definition != nil {
		parts = body.Definition.Parts
	}
	parts = notebookExecutableParts(body.Type, parts)
	if code, msg := a.definitionRejection(body.Type, parts); msg != "" {
		writeErr(w, http.StatusBadRequest, code, msg)
		return
	}
	if err := a.Store.CreateItem(it, parts); err != nil {
		// The pre-check above catches the ordinary case; this is the
		// concurrent-create race the DB constraint closes.
		if errors.Is(err, store.ErrNameConflict) {
			writeErr(w, http.StatusConflict, "ItemDisplayNameAlreadyInUse",
				"An item of this type with this display name already exists in the workspace.")
			return
		}
		writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	a.applyCreationPayload(it, body.CreationPayload)
	// A Direct Lake model declares which lakehouse tables it reads, so its
	// definition is the moment that binding becomes a recordable hop.
	if it.Type == "SemanticModel" {
		a.recordModelLineage(it, p)
	}
	a.audit(p, &store.ActivityEvent{Operation: store.OpCreateArtifact,
		WorkspaceID: it.WorkspaceID, ArtifactID: it.ID, ArtifactName: it.DisplayName,
		Properties: map[string]any{"ArtifactKind": it.Type}})
	// A definition-bearing create has always been an LRO here. ForceLRO makes
	// the OTHER kind async too, which is the case a real tenant was measured
	// taking: Create Warehouse documents 201 and 202 and answered 202, and it
	// "does not support create a warehouse with definition" — so the item type
	// observed to be asynchronous is precisely the one that could never reach
	// the branch below. A client that indexes the 201 body gets `None["id"]`
	// against a tenant, which is how this was found.
	if body.Definition == nil && !a.ForceLRO {
		writeJSON(w, http.StatusCreated, a.itemView(r, it))
		return
	}
	a.startOperation(w, r, "CreateItem", it.ID)
}

func (a *API) getItem(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	wid := r.PathValue("wid")
	if _, _, ok := a.requireRole(w, wid, p, store.RoleViewer); !ok {
		return
	}
	it, err := a.Store.GetItem(wid, r.PathValue("iid"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "ItemNotFound", "The item is not available.")
		return
	}
	writeJSON(w, http.StatusOK, a.itemView(r, it))
}

func (a *API) updateItem(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	wid := r.PathValue("wid")
	if _, _, ok := a.requireRole(w, wid, p, store.RoleContributor); !ok {
		return
	}
	it, err := a.Store.GetItem(wid, r.PathValue("iid"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "ItemNotFound", "The item is not available.")
		return
	}
	var body struct {
		DisplayName *string `json:"displayName"`
		Description *string `json:"description"`
		Properties  *struct {
			ActiveValueSetName *string `json:"activeValueSetName"`
		} `json:"properties"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "InvalidRequest", "Malformed JSON body.")
		return
	}
	if body.Properties != nil && body.Properties.ActiveValueSetName != nil {
		if it.Type != "VariableLibrary" {
			writeErr(w, http.StatusBadRequest, "InvalidRequest",
				"activeValueSetName is only valid on a VariableLibrary.")
			return
		}
		// Deliberately NOT validated against the definition's value sets. The
		// library's default values are themselves a value set and have no
		// file under valueSets/, so a name that matches no file is the
		// ordinary "the default set is active" case, not an error. Rejecting
		// unknown names here would make every library without alternative
		// sets unsettable.
		if err := a.Store.SetItemProperties(it.ID, map[string]string{
			propActiveValueSet: *body.Properties.ActiveValueSetName,
		}); err != nil {
			writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
			return
		}
	}
	if body.DisplayName != nil && *body.DisplayName != it.DisplayName {
		if taken, err := a.Store.ItemNameTaken(wid, *body.DisplayName, it.Type, it.ID); err != nil {
			writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
			return
		} else if taken {
			writeErr(w, http.StatusConflict, "ItemDisplayNameAlreadyInUse",
				"An item of this type with this display name already exists in the workspace.")
			return
		}
		it.DisplayName = *body.DisplayName
	}
	if body.Description != nil {
		it.Description = *body.Description
	}
	if err := a.Store.UpdateItem(it); err != nil {
		if errors.Is(err, store.ErrNameConflict) {
			writeErr(w, http.StatusConflict, "ItemDisplayNameAlreadyInUse",
				"An item of this type with this display name already exists in the workspace.")
			return
		}
		writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	a.audit(p, &store.ActivityEvent{Operation: store.OpUpdateArtifact,
		WorkspaceID: it.WorkspaceID, ArtifactID: it.ID, ArtifactName: it.DisplayName,
		Properties: map[string]any{"ArtifactKind": it.Type}})
	// itemView rather than the bare item: the REST reference's own update
	// sample echoes `properties` back, and a caller that just set
	// activeValueSetName has no other way to confirm it took.
	writeJSON(w, http.StatusOK, a.itemView(r, it))
}

func (a *API) deleteItem(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	wid := r.PathValue("wid")
	if _, _, ok := a.requireRole(w, wid, p, store.RoleContributor); !ok {
		return
	}
	// Read the item before removing it: the audit record names what was
	// deleted, and after the delete there is nothing left to name it from.
	deleted, _ := a.Store.GetItem(wid, r.PathValue("iid"))
	if err := a.Store.DeleteItem(wid, r.PathValue("iid")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "ItemNotFound", "The item is not available.")
			return
		}
		writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	if deleted != nil {
		a.audit(p, &store.ActivityEvent{Operation: store.OpDeleteArtifact,
			WorkspaceID: wid, ArtifactID: deleted.ID, ArtifactName: deleted.DisplayName,
			Properties: map[string]any{"ArtifactKind": deleted.Type}})
	}
	w.WriteHeader(http.StatusOK)
}

// ---- operations ----

// fabricOperationTime renders a timestamp the way a tenant does: ISO 8601 with
// up to 7 fractional digits, TRAILING ZEROS TRIMMED, and NO `Z`.
//
// MEASURED against a real tenant on 2026-08-11 by local_0cdd48fd, and it is NOT
// what the schema suggests — `string (date-time)` reads as RFC3339, which is
// what this emulator sent first. A strict parser that accepts
// `2026-08-11T07:23:41Z` rejects `2026-08-11T07:49:13.5612398`, so it passes
// here and fails there.
//
// The width VARIES: `…07:49:13.5612398` is 7 digits and `…08:00:43.654668` is
// 6, from the same tenant minutes apart. Go's `9`s trim; its `0`s pad.
//
// The 6-digit sample is the WITNESS for trimming, and it settles the rule
// without appealing to any documentation about .NET: a fixed-width emitter
// would have written `.6546680` for that instant. Only trimming produces six
// digits. That matters because a fixed `.0000000` emitter passes a test
// asserting exactly 7 while a tenant sending 6 fails it — code and test wrong
// together, green together.
//
// Our clock is second-granular, so every digit trims and we emit no fractional
// part at all. That is the HONEST rendering of the precision we actually have,
// rather than seven fabricated zeros claiming sub-second resolution we do not
// carry. ONE STEP OF THIS IS STILL INFERENCE and is marked as such: the samples
// witness trimming inside a non-zero fraction, not the whole-second case where
// the decimal point itself disappears. That follows from the same rule, and a
// tenant timestamp landing on an exact second would witness it directly.
const fabricOperationTime = "2006-01-02T15:04:05.9999999"

// operationBody is the poll response.
type operationBody struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	// The three fields Fabric's OperationState documents and this emulator did
	// not send. A client rendering progress, or logging when an operation
	// started, saw nothing locally and real values on a tenant — a divergence
	// that only surfaces in production, which is the worst place to find one.
	//
	// `id` above is NOT in the documented shape. It is kept because removing a
	// field clients here may already read would be a gratuitous break, and an
	// extra field is harmless where a missing one is not.
	CreatedTimeUtc     string `json:"createdTimeUtc"`
	LastUpdatedTimeUtc string `json:"lastUpdatedTimeUtc"`
	// A POINTER so it can be null, which is what a tenant sends while the
	// operation runs. No omitempty: the key is always present, only its value
	// varies. See Operation.PercentCompleteAt.
	PercentComplete *int `json:"percentComplete"`
	// NOT omitempty. A tenant sends `"error": null` on every non-failed poll,
	// and a client doing `body["error"]` tells a null apart from a missing key
	// the hard way.
	Error *operationError `json:"error"`
	// Undocumented in the reference and present on EVERY tenant response —
	// Running, Succeeded and Failed — null in all three samples. So the keys are
	// measured and their semantics are not: emitting null is what the evidence
	// supports, and inventing a value would be the fabrication this whole PR is
	// about. A client reading `resultContentType` to decide how to parse the
	// result at least finds the key.
	BlobInfoID        *string `json:"blobInfoId"`
	ResultContentType *string `json:"resultContentType"`
}

// operationError is the operation's own error shape, which is NARROWER than the
// documented ErrorResponse: measured on a failed SemanticModel create, it
// carries errorCode, message and isRetriable, with no moreDetails,
// relatedResource or requestId.
type operationError struct {
	ErrorCode string `json:"errorCode"`
	Message   string `json:"message"`
	// Measured present and false. A client deciding whether to retry has
	// nothing to read locally without it.
	IsRetriable bool `json:"isRetriable"`
}

func (a *API) getOperation(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	op, err := a.Store.GetOperation(r.PathValue("oid"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "OperationNotFound", "No such operation.")
		return
	}
	now := a.Store.Now()
	body := operationBody{
		ID:                 op.ID,
		Status:             op.StatusAt(now),
		CreatedTimeUtc:     time.Unix(op.CreatedAt, 0).UTC().Format(fabricOperationTime),
		LastUpdatedTimeUtc: time.Unix(op.LastUpdatedAt(now), 0).UTC().Format(fabricOperationTime),
		PercentComplete:    op.PercentCompleteAt(now),
	}
	if body.Status == store.OpFailed {
		body.Error = &operationError{ErrorCode: op.FailWith, Message: "The operation failed."}
		if op.FailMessage != "" {
			body.Error.Message = op.FailMessage
		}
	}
	// The polling headers, per the documented samples. `x-ms-operation-id` is on
	// every poll; `Location` MOVES — it names the state URL while the operation
	// runs and the RESULT URL once it succeeds, which is how a client following
	// Location alone reaches the result without constructing a URL. Retry-After
	// appears only while there is still something to wait for; the completed
	// sample carries none, and sending one would tell a finished client to sleep.
	w.Header().Set("x-ms-operation-id", op.ID)
	// externalBase, not a hardcoded https: the emulator also runs with
	// -disable-tls, and a client following Location — the documented way to
	// reach the result — then dialled TLS at a plaintext port and got
	// WRONG_VERSION_NUMBER. Every documented path has to work in both modes.
	base := externalBase(r) + "/v1/operations/" + op.ID
	switch {
	case body.Status == store.OpSucceeded && op.ResultRef != "":
		w.Header().Set("Location", base+"/result")
	case body.Status == store.OpNotStarted || body.Status == store.OpRunning:
		w.Header().Set("Location", base)
		w.Header().Set("Retry-After", fmt.Sprintf("%d", a.RetryAfterSeconds))
	}
	writeJSON(w, http.StatusOK, body)
}

func (a *API) getOperationResult(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	op, err := a.Store.GetOperation(r.PathValue("oid"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "OperationNotFound", "No such operation.")
		return
	}
	if op.StatusAt(a.Store.Now()) != store.OpSucceeded {
		writeErr(w, http.StatusBadRequest, "OperationNotComplete", "The operation has not succeeded.")
		return
	}
	switch op.Kind {
	case "CreateItem":
		it, err := a.Store.GetItemByID(op.ResultRef)
		if err != nil {
			writeErr(w, http.StatusNotFound, "ItemNotFound", "The operation result is gone.")
			return
		}
		writeJSON(w, http.StatusOK, it)
	case "GetItemDefinition":
		// The definition is read at RESULT time, not at request time, so the
		// operation carries the item id rather than a snapshot. That matches
		// the surface's own contract — the result is fetched after the
		// operation succeeds — and avoids a stale copy sitting in the store.
		parts, err := a.Store.GetDefinition(op.ResultRef)
		if err != nil {
			writeErr(w, http.StatusNotFound, "ItemNotFound", "The operation result is gone.")
			return
		}
		writeJSON(w, http.StatusOK, definitionResponse(parts))
	case "InitializeGitConnection":
		body, err := a.gitInitializeState(op.ResultRef)
		if err != nil {
			writeErr(w, http.StatusNotFound, "WorkspaceNotConnectedToGit",
				"The workspace is no longer connected to git.")
			return
		}
		writeJSON(w, http.StatusOK, body)
	case "Deploy":
		// "For 24 hours after the deployment is completed, the extended
		// deployment information is available in the Get Operation Result
		// API" — here it lives as long as the store does.
		dep, err := a.Store.GetDeploymentOperationByID(op.ResultRef)
		if err != nil {
			writeErr(w, http.StatusNotFound, "OperationNotFound", "The deployment result is gone.")
			return
		}
		writeJSON(w, http.StatusOK, dep)
	default:
		// Always JSON with a Content-Type — clients (fabric-cicd) parse the
		// header unconditionally.
		writeJSON(w, http.StatusOK, map[string]any{})
	}
}

// moveItem reparents an item into a workspace folder.
//
//	POST /v1/workspaces/{wid}/items/{iid}/move  {"targetFolderId": "<guid>"}
//
// fabric-cicd calls this on every redeploy where the item's folder in the
// repository differs from the deployed one, so without it a second publish of
// any repository that nests items in folders fails on every nested item.
// An empty or omitted targetFolderId moves the item back to the workspace root.
func (a *API) moveItem(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	wid, iid := r.PathValue("wid"), r.PathValue("iid")
	if _, _, ok := a.requireRole(w, wid, p, store.RoleContributor); !ok {
		return
	}
	it, err := a.Store.GetItem(wid, iid)
	if err != nil || it == nil {
		writeErr(w, http.StatusNotFound, "ItemNotFound", "item not found")
		return
	}
	var body struct {
		TargetFolderID string `json:"targetFolderId"`
	}
	if r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "InvalidRequest", "malformed body")
			return
		}
	}
	target := strings.TrimSpace(body.TargetFolderID)
	// Fabric rejects a move into a folder that does not exist in the workspace;
	// silently accepting it would let a bad deploy look successful.
	if target != "" {
		folders, err := a.Store.ListFolders(wid)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
			return
		}
		found := false
		for _, f := range folders {
			if f.ID == target {
				found = true
				break
			}
		}
		if !found {
			writeErr(w, http.StatusNotFound, "FolderNotFound", "target folder not found in this workspace")
			return
		}
	}
	if err := a.Store.MoveItem(wid, iid, target); err != nil {
		writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	it.FolderID = target
	// MovedItems, not the bare item: Microsoft documents Move Item's 200 as
	// `{"value": [Item]}` -- the same envelope bulkMove already answers with --
	// and a caller reading the documented shape found no `value` here. Found by
	// check_openapi_conformance the first time a recording reached this route.
	// fabric-cicd, the client that calls it on a redeploy, stores the response
	// whole and reads no field from it, so the change cannot break that witness.
	writeJSON(w, http.StatusOK, map[string]any{"value": []*store.Item{it}})
}

// bulkMoveItems reparents many items in one request.
//
//	POST /v1/workspaces/{wid}/items/bulkMove  {"items":[...], "targetFolderId": "<guid>"}
//
// Documented limit is 50. Missing items or a missing target folder fail the
// whole call; nothing is moved in that case because every id is resolved
// before the first write.
func (a *API) bulkMoveItems(w http.ResponseWriter, r *http.Request, p *auth.Principal) {
	wid := r.PathValue("wid")
	if _, _, ok := a.requireRole(w, wid, p, store.RoleContributor); !ok {
		return
	}
	var body struct {
		Items          []string `json:"items"`
		TargetFolderID string   `json:"targetFolderId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Items) == 0 {
		writeErr(w, http.StatusBadRequest, "InvalidRequest", "items is required.")
		return
	}
	if len(body.Items) > 50 {
		writeErr(w, http.StatusBadRequest, "InvalidRequest", "A single request cannot contain more than 50 items.")
		return
	}
	target := strings.TrimSpace(body.TargetFolderID)
	if target != "" {
		if _, err := a.Store.GetFolder(wid, target); err != nil {
			writeErr(w, http.StatusNotFound, "FolderNotFound", "target folder not found in this workspace")
			return
		}
	}
	moved := make([]*store.Item, 0, len(body.Items))
	for _, id := range body.Items {
		it, err := a.Store.GetItem(wid, id)
		if err != nil || it == nil {
			writeErr(w, http.StatusNotFound, "ItemNotFound", "item not found")
			return
		}
		moved = append(moved, it)
	}
	for _, it := range moved {
		if err := a.Store.MoveItem(wid, it.ID, target); err != nil {
			writeErr(w, http.StatusInternalServerError, "InternalError", err.Error())
			return
		}
		it.FolderID = target
	}
	writeJSON(w, http.StatusOK, map[string]any{"value": moved})
}
