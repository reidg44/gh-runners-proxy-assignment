package bootstrap

import (
	"errors"
	"fmt"
	"testing"

	"github.com/actions/scaleset"
)

func TestIsSessionConflict(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "SDK conflict wrapped by caller",
			err:  fmt.Errorf("create message session: %w", fmt.Errorf("%w: request failed(status=%q)", scaleset.ConflictError, "409 Conflict")),
			want: true,
		},
		{
			name: "other SDK error",
			err:  fmt.Errorf("create message session: %w", scaleset.NotFoundError),
			want: false,
		},
		{
			name: "untyped error",
			err:  errors.New("connection refused"),
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isSessionConflict(tt.err); got != tt.want {
				t.Errorf("isSessionConflict(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
