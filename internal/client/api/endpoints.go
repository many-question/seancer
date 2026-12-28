package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

func (c *Client) Info(ctx context.Context) (proto.Info, error) {
	info, err := c.ServerInfo(ctx)
	return info.Info, err
}

// ServerInfo retains optional build metadata when advertised by a server.
type ServerInfo struct {
	proto.Info
	PeerNotAfter  *time.Time `json:"-"`
	ServerVersion string     `json:"server_version,omitempty"`
}

func (c *Client) ServerInfo(ctx context.Context) (out ServerInfo, err error) {
	_, err = c.json(ctx, "GET", "info", nil, nil, &out)
	return
}

func (c *Client) Kinds(ctx context.Context) (out proto.KindsResponse, err error) {
	_, err = c.json(ctx, "GET", "kinds", nil, nil, &out)
	return
}

func (c *Client) Kind(ctx context.Context, r proto.KindRequest) (out proto.Kind, err error) {
	_, err = c.json(ctx, "GET", "kinds/"+url.PathEscape(r.Kind), nil, nil, &out)
	return
}

func (c *Client) Quote(ctx context.Context, r proto.QuoteRequest) (out proto.Quote, err error) {
	_, err = c.json(ctx, "POST", "quotes", nil, r, &out)
	return
}

func (c *Client) Usage(ctx context.Context, r proto.UsageRequest) (out proto.Usage, err error) {
	q := url.Values{}
	if r.Since != nil {
		q.Set("since", r.Since.UTC().Format(time.RFC3339Nano))
	}
	_, err = c.json(ctx, "GET", "usage", q, nil, &out)
	return
}

func set(q url.Values, k, v string) {
	if v != "" {
		q.Set(k, v)
	}
}

func number(q url.Values, k string, v *int64) {
	if v != nil {
		q.Set(k, strconv.FormatInt(*v, 10))
	}
}

func (c *Client) ListFiles(ctx context.Context, r proto.ListFilesRequest) (out proto.ListFilesResponse, err error) {
	q := url.Values{}
	set(q, "dir", r.Dir)
	set(q, "after", r.After)
	_, err = c.json(ctx, "GET", "files", q, nil, &out)
	return
}

type FileEntry = proto.File

func (c *Client) PutFile(ctx context.Context, r proto.PutFileRequest) (FileEntry, bool, error) {
	var out FileEntry
	if strings.Contains(r.Name, "/") {
		return out, false, errors.New("upload name must be a single segment")
	}
	status, err := c.json(ctx, "PUT", "files/"+url.PathEscape(r.Name), nil, r, &out)
	return out, status == 201, err
}

func filePath(path string) string {
	parts := strings.Split(path, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return "files/" + strings.Join(parts, "/")
}

type Download struct {
	proto.GetFileResponse
	StatusCode int
	Header     http.Header
}

// GetFile transfers ownership of Body to the caller.
func (c *Client) GetFile(ctx context.Context, r proto.GetFileRequest) (Download, error) {
	resp, err := c.exchange(ctx, "GET", filePath(r.Path), nil, nil, "", r.Range)
	if err != nil {
		return Download{}, err
	}
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		resp.Body.Close()
		return Download{}, errors.New("unexpected download status")
	}
	return Download{proto.GetFileResponse{Body: resp.Body, ContentLength: resp.ContentLength, ContentRange: resp.Header.Get("Content-Range")}, resp.StatusCode, resp.Header}, nil
}

func (c *Client) DeleteFile(ctx context.Context, r proto.DeleteFileRequest) (out proto.DeleteResponse, err error) {
	_, err = c.json(ctx, "DELETE", filePath(r.Path), nil, nil, &out)
	return
}

func (c *Client) SubmitTask(ctx context.Context, r proto.TaskRequest) (proto.Task, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return proto.Task{}, errors.New("invalid task JSON")
	}
	return c.SendTask(ctx, raw)
}

// SendTask sends the exact stored body, including extensions and request_id.
func (c *Client) SendTask(ctx context.Context, raw json.RawMessage) (proto.Task, error) {
	out, _, err := c.SendTaskStatus(ctx, raw)
	return out, err
}

// SendTaskStatus distinguishes a created task from an HTTP 200 replay.
func (c *Client) SendTaskStatus(ctx context.Context, raw json.RawMessage) (proto.Task, int, error) {
	var out proto.Task
	status, err := c.send(ctx, "tasks", raw, &out)
	if err == nil && out.ID == "" {
		err = unknownSubmit{errors.New("missing task id")}
	}
	return out, status, err
}

func (c *Client) SubmitBatch(ctx context.Context, r proto.BatchTaskRequest) (proto.BatchTaskResponse, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return proto.BatchTaskResponse{}, errors.New("invalid batch JSON")
	}
	return c.SendBatch(ctx, raw)
}

// SendBatch is the batch counterpart of SendTask.
func (c *Client) SendBatch(ctx context.Context, raw json.RawMessage) (proto.BatchTaskResponse, error) {
	var out proto.BatchTaskResponse
	var envelope struct{ Tasks map[string]json.RawMessage }
	if err := json.Unmarshal(raw, &envelope); err != nil || len(envelope.Tasks) == 0 {
		return out, errors.New("expected batch tasks")
	}
	_, err := c.send(ctx, "tasks/batch", raw, &out)
	if err == nil {
		for name := range envelope.Tasks {
			if out.Tasks[name].ID == "" {
				return out, unknownSubmit{errors.New("missing batch task id")}
			}
		}
	}
	return out, err
}

func (c *Client) ListTasks(ctx context.Context, r proto.ListTasksRequest) (out proto.ListTasksResponse, err error) {
	q := url.Values{}
	set(q, "kind", r.Kind)
	set(q, "state", string(r.State))
	set(q, "mode", string(r.Mode))
	set(q, "parent", r.Parent)
	set(q, "before", r.Before)
	if r.Limit != 0 {
		q.Set("limit", strconv.Itoa(r.Limit))
	}
	for k, v := range r.Labels {
		q.Add("label", k+":"+v)
	}
	_, err = c.json(ctx, "GET", "tasks", q, nil, &out)
	return
}

func (c *Client) GetTask(ctx context.Context, r proto.GetTaskRequest) (out proto.Task, err error) {
	q := url.Values{}
	if r.WaitS != 0 {
		number(q, "wait", &r.WaitS)
	}
	set(q, "until", r.Until)
	_, err = c.json(ctx, "GET", "tasks/"+url.PathEscape(r.ID), q, nil, &out)
	return
}

func (c *Client) CancelTask(ctx context.Context, r proto.CancelTaskRequest) (out proto.Task, err error) {
	out, _, err = c.CancelTaskStatus(ctx, r)
	return
}

// CancelTaskStatus lets callers require HTTP 200 for a conditional withdrawal.
func (c *Client) CancelTaskStatus(ctx context.Context, r proto.CancelTaskRequest) (out proto.Task, status int, err error) {
	q := url.Values{}
	number(q, "if_version", r.IfVersion)
	status, err = c.json(ctx, "POST", "tasks/"+url.PathEscape(r.ID)+"/cancel", q, nil, &out)
	return
}

func (c *Client) DeleteTask(ctx context.Context, r proto.DeleteTaskRequest) (out proto.DeleteResponse, err error) {
	q := url.Values{}
	number(q, "if_version", r.IfVersion)
	_, err = c.json(ctx, "DELETE", "tasks/"+url.PathEscape(r.ID), q, nil, &out)
	return
}

func (c *Client) Purge(ctx context.Context, r proto.PurgeRequest) (out proto.PurgeResponse, err error) {
	_, err = c.json(ctx, "POST", "purge", nil, r, &out)
	return
}

func (c *Client) GetEvents(ctx context.Context, r proto.EventsRequest) (out proto.EventsResponse, err error) {
	q := url.Values{}
	number(q, "after", r.After)
	set(q, "task", r.Task)
	if r.WaitS != 0 {
		number(q, "wait", &r.WaitS)
	}
	_, err = c.json(ctx, "GET", "events", q, nil, &out)
	return
}

func (c *Client) PostEvent(ctx context.Context, r proto.PublishEventRequest) (out proto.Event, err error) {
	_, err = c.json(ctx, "POST", "events", nil, r, &out)
	return
}
