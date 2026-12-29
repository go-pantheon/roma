package service

import (
	"testing"

	adminv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/storage/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAddItemDirectlyRejected(t *testing.T) {
	t.Parallel()
	svc := NewStorageAdmin()
	reply, err := svc.AddItem(t.Context(), &adminv1.AddItemRequest{Id: 17, Items: map[int64]uint64{1: 5}})
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.Nil(t, reply)
}
