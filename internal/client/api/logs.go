package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/many-question/seancer/internal/proto"
)

func (r *Client) ReadLog(ctx context.Context, log string, tail int) ([]byte, int64, error) {
	var size int64
	const chunk = 64 << 10
	var pieces [][]byte
	var offset int64
	lines := 0
	for {
		rng := fmt.Sprintf("bytes=%d-%d", offset, offset+chunk-1)
		if tail == 0 {
			rng = "bytes=-1"
		} else if tail > 0 {
			if len(pieces) == 0 {
				rng = fmt.Sprintf("bytes=-%d", chunk)
			} else {
				rng = fmt.Sprintf("bytes=%d-%d", max(0, offset-chunk), offset-1)
			}
		}
		d, err := r.GetFile(ctx, proto.GetFileRequest{Path: log, Range: rng})
		if err != nil {
			return nil, 0, err
		}
		b, err := io.ReadAll(io.LimitReader(d.Body, chunk+1))
		d.Body.Close()
		if err != nil {
			return nil, 0, err
		}
		if len(b) == 0 && len(pieces) == 0 && d.ContentLength == 0 {
			return nil, 0, nil
		}
		var start, end, total int64
		_, e := fmt.Sscanf(d.ContentRange, "bytes %d-%d/%d", &start, &end, &total)
		if e != nil || len(b) > chunk || len(b) == 0 || end-start+1 != int64(len(b)) || start < 0 || end >= total {
			return nil, 0, errors.New("invalid log byte range")
		}
		if tail < 0 && start != offset || tail >= 0 && len(pieces) > 0 && end+1 != offset {
			return nil, 0, errors.New("invalid log byte range")
		}
		if len(pieces) == 0 {
			if tail >= 0 && end+1 != total {
				return nil, 0, errors.New("invalid log suffix range")
			}
			if tail == 0 {
				return nil, total, nil
			}
			size = total
		}
		pieces = append(pieces, b)
		if tail < 0 {
			offset = end + 1
			if offset == total {
				break
			}
		} else {
			offset = start
			lines += bytes.Count(b, []byte{'\n'})
			if start == 0 || lines > tail {
				break
			}
		}
	}
	if tail >= 0 {
		slices.Reverse(pieces)
	}
	b := bytes.Join(pieces, nil)
	if tail > 0 {
		for i := len(b) - 2; i >= 0; i-- {
			if b[i] == '\n' {
				tail--
				if tail == 0 {
					b = b[i+1:]
					break
				}
			}
		}
	}
	return b, size, nil
}

func (r *Client) AppendLog(ctx context.Context, log string, offset int64, out io.Writer) (int64, error) {
	d, err := r.GetFile(ctx, proto.GetFileRequest{Path: log, Range: fmt.Sprintf("bytes=%d-", offset)})
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.StatusCode == 416 {
			return 0, nil
		}
		return 0, err
	}
	defer d.Body.Close()
	if d.ContentLength == 0 {
		return 0, nil
	}
	var start, end, total int64
	_, err = fmt.Sscanf(d.ContentRange, "bytes %d-%d/%d", &start, &end, &total)
	if err != nil || start != offset || end < start || end+1 != total {
		return 0, errors.New("invalid log byte range")
	}
	return io.CopyN(out, d.Body, end-start+1)
}
