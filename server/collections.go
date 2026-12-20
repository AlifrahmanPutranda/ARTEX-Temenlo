package server

import (
	"net/http"
	"strconv"
)

// Asset collection API. A collection is the explicit member list produced by
// FOFA asset sync (see db/collections.go) and can be selected as a task target
// (task_scope kind='collection').

// GET /api/collections — list all collections (newest first), each with member count.
func (s *Server) listCollections(w http.ResponseWriter, r *http.Request) {
	if s.pg(w) == nil {
		return
	}
	cols, err := s.m.pg.ListCollections()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"collections": cols})
}

// DELETE /api/collections/{id} — delete a collection (members and task_scope rows
// referencing it are cascade-deleted).
func (s *Server) deleteCollection(w http.ResponseWriter, r *http.Request) {
	if s.pg(w) == nil {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "invalid collection id")
		return
	}
	if err := s.m.pg.DeleteCollection(id); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": true})
}
