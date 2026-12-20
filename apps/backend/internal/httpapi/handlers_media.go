package httpapi

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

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
	usedBytes, err := s.deps.Store.TotalMediaBytes(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load media usage failed"})
		return
	}
	byKind, err := s.deps.Store.MediaKindStats(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load media stats failed"})
		return
	}
	if byKind == nil {
		byKind = map[string]store.MediaKindStat{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"items":       items,
		"used_bytes":  usedBytes,
		"quota_bytes": s.deps.Media.QuotaBytes(),
		"by_kind":     byKind,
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
	id := r.PathValue("id")
	if err := s.deps.Media.DeleteMedia(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "media item not found"})
		return
	} else if err != nil {
		s.deps.Logger.Error("delete media failed", "id", id, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "delete media failed"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTriggerBackup(w http.ResponseWriter, r *http.Request) {
	if err := s.deps.Media.RunDailyBackup(r.Context()); err != nil {
		s.deps.Logger.Error("manual sqlite backup failed", "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "sqlite backup failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleMediaFile(w http.ResponseWriter, r *http.Request) {
	s.serveMediaObject(w, r, false)
}

func (s *Server) handleMediaThumb(w http.ResponseWriter, r *http.Request) {
	s.serveMediaObject(w, r, true)
}

func writeMediaError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return
	}
	writeJSON(w, status, map[string]string{"error": msg})
}

func setMediaCacheHeaders(w http.ResponseWriter, etag string, lastMod time.Time) {
	w.Header().Set("ETag", etag)
	if !lastMod.IsZero() {
		w.Header().Set("Last-Modified", lastMod.Format(http.TimeFormat))
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "private, max-age=300")
}

// serveMediaObject streams durable media directly from Oracle Object Storage (or LocalStore)
// via same-origin HTTP Range pass-through, avoiding OCI CORS & PAR API call overhead.
func (s *Server) serveMediaObject(w http.ResponseWriter, r *http.Request, thumb bool) {
	item, err := s.deps.Store.GetMediaItem(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeMediaError(w, r, http.StatusNotFound, "media item not found")
		return
	}
	if err != nil {
		writeMediaError(w, r, http.StatusInternalServerError, "load media failed")
		return
	}

	key := item.ObjectKey
	etag := fmt.Sprintf(`"%s-file"`, item.ID)
	if thumb {
		if item.ThumbKey == "" {
			writeMediaError(w, r, http.StatusNotFound, "thumbnail not available")
			return
		}
		key = item.ThumbKey
		etag = fmt.Sprintf(`"%s-thumb"`, item.ID)
	}

	lastMod := item.CreatedAt.UTC().Truncate(time.Second)

	// Evaluate conditional validators before any MediaStore call to avoid OCI API overhead.
	if inm := strings.TrimSpace(strings.Join(r.Header.Values("If-None-Match"), ",")); inm != "" {
		if ifNoneMatchMatches(inm, etag) {
			setMediaCacheHeaders(w, etag, lastMod)
			w.WriteHeader(http.StatusNotModified)
			return
		}
	} else if !lastMod.IsZero() {
		if imsRaw := strings.TrimSpace(r.Header.Get("If-Modified-Since")); imsRaw != "" {
			if ims, err := http.ParseTime(imsRaw); err == nil && !lastMod.After(ims.UTC()) {
				setMediaCacheHeaders(w, etag, lastMod)
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
	}

	if r.Method == http.MethodHead {
		meta, err := s.deps.MediaStore.Head(r.Context(), key)
		if errors.Is(err, storage.ErrNotFound) {
			writeMediaError(w, r, http.StatusNotFound, "object missing from storage")
			return
		}
		if err != nil {
			writeMediaError(w, r, http.StatusBadGateway, "storage head failed")
			return
		}
		setMediaCacheHeaders(w, etag, lastMod)
		w.Header().Set("Content-Type", meta.ContentType)
		w.Header().Set("Content-Length", strconv.FormatInt(meta.SizeBytes, 10))
		setDownloadDisposition(w, r, item.ID, meta.ContentType)
		w.WriteHeader(http.StatusOK)
		return
	}

	var br *storage.ByteRange
	if rawRange := combinedRangeHeader(r); rawRange != "" {
		if ifRangeMatches(r.Header.Get("If-Range"), etag, lastMod) {
			parsed, ignore, ok := parseHTTPRange(rawRange)
			if !ok {
				s.writeRangeNotSatisfiable(w, r, key, item, thumb, nil)
				return
			}
			if !ignore {
				br = parsed
			}
		}
	}

	// Short-circuit out-of-bounds ranges locally when exact object size is known from SQLite,
	// avoiding wasted OCI Always Free GetRange/Head calls.
	if br != nil && br.Suffix == 0 && (!thumb || item.ThumbKey == item.ObjectKey) && item.SizeBytes > 0 && br.Start >= item.SizeBytes {
		s.writeRangeNotSatisfiable(w, r, key, item, thumb, nil)
		return
	}

	stream, err := s.deps.MediaStore.GetRange(r.Context(), key, br)
	if errors.Is(err, storage.ErrNotFound) {
		writeMediaError(w, r, http.StatusNotFound, "object missing from storage")
		return
	}
	if errors.Is(err, storage.ErrRangeNotSatisfiable) {
		s.writeRangeNotSatisfiable(w, r, key, item, thumb, err)
		return
	}
	if err != nil {
		writeMediaError(w, r, http.StatusBadGateway, "storage read failed")
		return
	}
	defer func() { _ = stream.Body.Close() }()

	setMediaCacheHeaders(w, etag, lastMod)
	w.Header().Set("Content-Type", stream.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(stream.ContentLength, 10))
	setDownloadDisposition(w, r, item.ID, stream.ContentType)

	if stream.Partial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", stream.RangeStart, stream.RangeEnd, stream.TotalSize))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	_, _ = io.Copy(w, stream.Body)
}

func combinedRangeHeader(r *http.Request) string {
	vals := r.Header.Values("Range")
	if len(vals) == 0 {
		return ""
	}
	var nonEmpty []string
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			nonEmpty = append(nonEmpty, t)
		}
	}
	return strings.Join(nonEmpty, ",")
}

func (s *Server) writeRangeNotSatisfiable(w http.ResponseWriter, r *http.Request, key string, item store.MediaItem, thumb bool, rangeErr error) {
	total := int64(-1)
	var rnsErr *storage.RangeNotSatisfiableError
	if errors.As(rangeErr, &rnsErr) && rnsErr.TotalSize >= 0 {
		total = rnsErr.TotalSize
	} else if (!thumb || item.ThumbKey == item.ObjectKey) && item.SizeBytes > 0 {
		total = item.SizeBytes
	} else {
		if meta, err := s.deps.MediaStore.Head(r.Context(), key); err == nil {
			total = meta.SizeBytes
		}
	}
	if total >= 0 {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
	}
	w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
}

func setDownloadDisposition(w http.ResponseWriter, r *http.Request, itemID, contentType string) {
	if r.URL.Query().Get("download") != "1" {
		return
	}
	ext := ".bin"
	if strings.Contains(contentType, "mp4") {
		ext = ".mp4"
	} else if strings.Contains(contentType, "jpeg") {
		ext = ".jpg"
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s%s"`, itemID, ext))
}

func ifNoneMatchMatches(header, etag string) bool {
	if strings.TrimSpace(header) == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		cand := strings.TrimSpace(part)
		if cand == "*" {
			return true
		}
		if strings.HasPrefix(cand, "W/") {
			cand = strings.TrimSpace(strings.TrimPrefix(cand, "W/"))
		}
		if cand == etag {
			return true
		}
	}
	return false
}

func ifRangeMatches(header, etag string, lastMod time.Time) bool {
	h := strings.TrimSpace(header)
	if h == "" {
		return true
	}
	// RFC 9110 §13.1.5: ETag in If-Range must use strong comparison (weak W/ never matches).
	if strings.HasPrefix(h, `"`) {
		return h == etag
	}
	if strings.HasPrefix(h, "W/") {
		return false
	}
	if !lastMod.IsZero() {
		if t, err := http.ParseTime(h); err == nil {
			return t.UTC().Equal(lastMod.UTC())
		}
	}
	return false
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// parseHTTPRange parses a single HTTP Range header according to RFC 9110 §14.1.2.
// Returns (br, ignore, ok):
//   - ignore == true: unknown unit or multi-range -> caller ignores Range and serves 200 OK
//   - ok == false: syntactically invalid bytes range -> caller responds 416
func parseHTTPRange(header string) (*storage.ByteRange, bool, bool) {
	h := strings.TrimSpace(header)
	unit, spec, hasEq := strings.Cut(h, "=")
	if !hasEq {
		return nil, true, true
	}
	if !strings.EqualFold(strings.TrimSpace(unit), "bytes") {
		return nil, true, true
	}
	// Multi-range requests (including combined multi-header Range) fall back to full 200 OK response.
	if strings.Contains(spec, ",") {
		return nil, true, true
	}

	startStr, endStr, hasDash := strings.Cut(strings.TrimSpace(spec), "-")
	if !hasDash {
		return nil, false, false
	}

	if startStr == "" {
		if !isASCIIDigits(endStr) {
			return nil, false, false
		}
		suffix, err := strconv.ParseInt(endStr, 10, 64)
		if errors.Is(err, strconv.ErrRange) {
			suffix = math.MaxInt64
		} else if err != nil || suffix <= 0 {
			return nil, false, false
		}
		return &storage.ByteRange{Suffix: suffix}, false, true
	}

	if !isASCIIDigits(startStr) {
		return nil, false, false
	}
	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 {
		return nil, false, false
	}
	end := int64(-1)
	if endStr != "" {
		if !isASCIIDigits(endStr) {
			return nil, false, false
		}
		parsedEnd, err := strconv.ParseInt(endStr, 10, 64)
		if errors.Is(err, strconv.ErrRange) {
			end = -1
		} else if err != nil || parsedEnd < start {
			return nil, false, false
		} else {
			end = parsedEnd
		}
	}
	return &storage.ByteRange{Start: start, End: end}, false, true
}
