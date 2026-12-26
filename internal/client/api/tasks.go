package api

import (
	"context"
	"errors"

	"github.com/many-question/seancer/internal/proto"
)

func (r *Client) AllTasks(ctx context.Context, q proto.ListTasksRequest) ([]proto.Task, error) {
	q.Limit = 1000
	tasks := []proto.Task{}
	for {
		page, err := r.ListTasks(ctx, q)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, page.Items...)
		if !page.Truncated {
			return tasks, nil
		}
		if len(page.Items) == 0 || tasks[len(tasks)-1].ID == q.Before {
			return nil, errors.New("invalid task cursor")
		}
		q.Before = tasks[len(tasks)-1].ID
	}
}
