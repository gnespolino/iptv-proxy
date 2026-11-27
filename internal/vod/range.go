package vod

import (
	"errors"
	"mime"
	"strconv"
	"strings"
)

var errInvalidRange = errors.New("vod: invalid or unsatisfiable range")

type byteRange struct {
	start int64
	end   int64 // inclusive
}

// parseRange parses a single HTTP bytes Range header against a known file size.
// An empty header returns the full range [0, size-1] with isPartial=false.
// Invalid or unsatisfiable ranges return errInvalidRange (HTTP 416).
func parseRange(header string, size int64) (rng byteRange, isPartial bool, err error) {
	header = strings.TrimSpace(header)
	if header == "" {
		if size <= 0 {
			return byteRange{start: 0, end: -1}, false, nil
		}
		return byteRange{start: 0, end: size - 1}, false, nil
	}
	if size <= 0 {
		return byteRange{}, false, errInvalidRange
	}
	spec, ok := strings.CutPrefix(header, "bytes=")
	if !ok {
		return byteRange{}, false, errInvalidRange
	}
	// Only single-range requests are supported for streaming read-through.
	if strings.Contains(spec, ",") {
		spec, _, _ = strings.Cut(spec, ",")
	}
	spec = strings.TrimSpace(spec)
	startStr, endStr, ok := strings.Cut(spec, "-")
	if !ok {
		return byteRange{}, false, errInvalidRange
	}
	startStr = strings.TrimSpace(startStr)
	endStr = strings.TrimSpace(endStr)

	if startStr == "" {
		// Suffix range: bytes=-N
		if endStr == "" {
			return byteRange{}, false, errInvalidRange
		}
		suffix, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffix <= 0 {
			return byteRange{}, false, errInvalidRange
		}
		if suffix >= size {
			return byteRange{start: 0, end: size - 1}, true, nil
		}
		return byteRange{start: size - suffix, end: size - 1}, true, nil
	}

	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 || start >= size {
		return byteRange{}, false, errInvalidRange
	}
	if endStr == "" {
		return byteRange{start: start, end: size - 1}, true, nil
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || end < start {
		return byteRange{}, false, errInvalidRange
	}
	if end >= size {
		end = size - 1
	}
	return byteRange{start: start, end: end}, true, nil
}

// totalFromContentRange extracts the total length from "bytes start-end/total" or "bytes */total".
// Returns -1 if unknown or malformed.
func totalFromContentRange(cr string) int64 {
	_, total, ok := strings.Cut(cr, "/")
	if !ok {
		return -1
	}
	total = strings.TrimSpace(total)
	if total == "" || total == "*" {
		return -1
	}
	n, err := strconv.ParseInt(total, 10, 64)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

// contentTypeForExt resolves a sensible Content-Type for common media extensions.
func contentTypeForExt(ext string) string {
	ext = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), "."))
	switch ext {
	case "mp4", "m4v":
		return "video/mp4"
	case "mkv":
		return "video/x-matroska"
	case "avi":
		return "video/x-msvideo"
	case "ts":
		return "video/mp2t"
	case "webm":
		return "video/webm"
	case "mov":
		return "video/quicktime"
	case "":
		return "application/octet-stream"
	}
	if ct := mime.TypeByExtension("." + ext); ct != "" {
		return ct
	}
	return "application/octet-stream"
}
