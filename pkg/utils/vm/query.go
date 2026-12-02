package vm

import (
	"context"
	"time"
)

// QuerySingleValue executes an instant query and returns the first sample's float64 value.
func QuerySingleValue(ctx context.Context, client *Client, query string) (float64, error) {
	result, _, err := client.Query(ctx, query, time.Now())
	if err != nil {
		return 0, err
	}

	vector, ok := result.(Vector)
	if !ok || len(vector) == 0 {
		return 0, nil
	}

	return vector[0].Value, nil
}
