package httpapi

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
)

func (s *Server) handleListMedia(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	items, err := s.deps.Store.ListMediaItems(r.Context(), store.MediaFilter{
		CameraID:   q.Get("camera_id"),
		Kind:       q.Get("kind"),
		PinnedOnly: q.Get("pinned") == "true" || q.Get("pinned") == "1",
		Limit:      limit,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "list media failed"})
		return
	}
	usedBytes, _ := s.deps.Store.TotalMediaBytes(r.Context())

	writeJSON(w, http.StatusOK, map[string]any{
		"items":       items,
		"used_bytes":  usedBytes,
		"quota_bytes": s.deps.Media.QuotaBytes(),
	})
}

func (s *Server) handlePatchMedia(w http.ResponseWriter, r *http.Request) {
	item, err := s.deps.Store.GetMediaItem(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "media item not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load media item failed"})
		return
	}

	var req struct {
		Title  *string `json:"title"`
		Pinned *bool   `json:"pinned"`
	}
	if !decodeJSON(w, r, &req, 16<<10) {
		return
	}
	title := item.Title
	pinned := item.Pinned
	if req.Title != nil && strings.TrimSpace(*req.Title) != "" {
		title = strings.TrimSpace(*req.Title)
	}
	if req.Pinned != nil {
		pinned = *req.Pinned
	}

	updated, err := s.deps.Store.UpdateMediaItem(r.Context(), item.ID, title, pinned)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "update media failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": updated})
}

func (s *Server) handleDeleteMedia(w http.ResponseWriter, r *http.Request) {
	if err := s.deps.Media.DeleteMedia(r.Context(), r.PathValue("id")); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "media item not found"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMediaFile(w http.ResponseWriter, r *http.Request) {
	s.serveMediaObject(w, r, false)
}

func (s *Server) handleMediaThumb(w http.ResponseWriter, r *http.Request) {
	s.serveMediaObject(w, r, true)
}

// serveMediaObject streams durable media directly from Oracle Object Storage (or LocalStore)
// via same-origin HTTP Range pass-through, avoiding OCI CORS & PAR API call overhead.
func (s *Server) serveMediaObject(w http.ResponseWriter, r *http.Request, thumb bool) {
	item, err := s.deps.Store.GetMediaItem(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "media item not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load media failed"})
		return
	}

	key := item.ObjectKey
	if thumb {
		if item.ThumbKey == "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "thumbnail not available"})
			return
		}
		key = item.ThumbKey
	}

	var br *storage.ByteRange
	if rawRange := r.Header.Get("Range"); rawRange != "" {
		parsed, ok := parseHTTPRange(rawRange)
		if !ok {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		br = parsed
	}

	stream, err := s.deps.MediaStore.GetRange(r.Context(), key, br)
	if errors.Is(err, storage.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "object missing from storage"})
		return
	}
	if err != nil {
		if br != nil && strings.Contains(err.Error(), "unsatisfiable") {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "storage read failed"})
		return
	}
	defer func() { _ = stream.Body.Close() }()

	w.Header().Set("Content-Type", stream.ContentType)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.Header().Set("Content-Length", strconv.FormatInt(stream.ContentLength, 10))
	if r.URL.Query().Get("download") == "1" {
		ext := ".bin"
		if strings.Contains(stream.ContentType, "mp4") {
			ext = ".mp4"
		} else if strings.Contains(stream.ContentType, "jpeg") {
			ext = ".jpg"
		}
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s%s"`, item.ID, ext))
	}

	if stream.Partial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", stream.RangeStart, stream.RangeEnd, stream.TotalSize))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	_, _ = io.Copy(w, stream.Body)
}

func parseHTTPRange(header string) (*storage.ByteRange, bool) {
	if !strings.HasPrefix(header, "bytes=") {
		return nil, false
	}
	spec := strings.TrimPrefix(header, "bytes=")
	// Multi-range not needed for browser <video>; take first range only.
	if comma := strings.IndexByte(spec, ','); comma >= 0 {
		spec = spec[:comma]
	}
	parts := strings.SplitN(strings.TrimSpace(spec), "-", 2)
	if len(parts) != 2 || parts[0] == "" {
		return nil, false
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 {
		return nil, false
	}
	end := int64(-1)
	if parts[1] != "" {
		parsedEnd, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || parsedEnd < start {
			return nil, false
		}
		end = parsedEnd
	}
	return &storage.ByteRange{Start: start, End: end}, true
}
