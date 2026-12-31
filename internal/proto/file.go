package proto

import (
	"io"
	"time"
)

// Files are streamed as bytes, never encoded in JSON.
type ListFilesRequest struct{ Dir, After string }
type PutFileRequest struct {
	Name string
	Body io.Reader
}

type GetFileRequest struct{ Path, Range string }
type GetFileResponse struct {
	Body          io.ReadCloser
	ContentRange  string
	ContentLength int64
}

type DeleteFileRequest struct{ Path string }
type File struct {
	Type       string    `json:"type,omitempty"`
	Path       string    `json:"path"`
	SizeBytes  int64     `json:"size_bytes"`
	SHA256     string    `json:"sha256,omitempty"`
	ModifiedAt time.Time `json:"modified_at"`
}

type ListFilesResponse struct {
	Items     []File `json:"items"`
	Truncated bool   `json:"truncated"`
}

type DeleteResponse struct {
	Deleted bool `json:"deleted"`
}
