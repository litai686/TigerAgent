package message

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// seedMessages creates n messages in the session and returns them in
// creation order.
func seedMessages(t *testing.T, svc Service, sessionID string, n int) []Message {
	t.Helper()
	msgs := make([]Message, 0, n)
	for i := 0; i < n; i++ {
		msg, err := svc.Create(t.Context(), sessionID, CreateMessageParams{
			Role: Assistant,
		})
		require.NoError(t, err)
		msgs = append(msgs, msg)
	}
	return msgs
}

func TestListLast(t *testing.T) {
	t.Parallel()
	svc, sessionID := newTestService(t)
	all := seedMessages(t, svc, sessionID, 5)

	page, err := svc.ListLast(t.Context(), sessionID, 3)
	require.NoError(t, err)
	require.Len(t, page, 3)
	// Ascending order, tail of the session.
	require.Equal(t, all[2].ID, page[0].ID)
	require.Equal(t, all[3].ID, page[1].ID)
	require.Equal(t, all[4].ID, page[2].ID)

	// Limit larger than the session returns everything.
	page, err = svc.ListLast(t.Context(), sessionID, 50)
	require.NoError(t, err)
	require.Len(t, page, 5)
	require.Equal(t, all[0].ID, page[0].ID)
}

func TestListBefore(t *testing.T) {
	t.Parallel()
	svc, sessionID := newTestService(t)
	all := seedMessages(t, svc, sessionID, 10)

	// Page strictly older than all[4]: messages 0..3 ascending.
	page, err := svc.ListBefore(t.Context(), sessionID, all[4].ID, 4)
	require.NoError(t, err)
	require.Len(t, page, 4)
	require.Equal(t, all[0].ID, page[0].ID)
	require.Equal(t, all[3].ID, page[3].ID)

	// Cursor at the oldest message: nothing older remains.
	page, err = svc.ListBefore(t.Context(), sessionID, all[0].ID, 4)
	require.NoError(t, err)
	require.Empty(t, page)

	// Unknown cursor (deleted anchor) falls back to ListLast.
	page, err = svc.ListBefore(t.Context(), sessionID, "no-such-message", 4)
	require.NoError(t, err)
	require.Len(t, page, 4)
	require.Equal(t, all[6].ID, page[0].ID)
	require.Equal(t, all[9].ID, page[3].ID)

	// Empty cursor behaves like ListLast.
	page, err = svc.ListBefore(t.Context(), sessionID, "", 2)
	require.NoError(t, err)
	require.Len(t, page, 2)
	require.Equal(t, all[8].ID, page[0].ID)
	require.Equal(t, all[9].ID, page[1].ID)
}

// ListLast/ListBefore must respect session boundaries: messages of
// other sessions never leak into a page.
func TestListPagesSessionScoped(t *testing.T) {
	t.Parallel()
	svc, sessionID := newTestService(t)
	seedMessages(t, svc, sessionID, 3)

	other, err := svc.Create(t.Context(), sessionID, CreateMessageParams{Role: User})
	require.NoError(t, err)
	_ = other

	page, err := svc.ListLast(t.Context(), "other-session", 10)
	require.NoError(t, err)
	require.Empty(t, page)

	page, err = svc.ListBefore(t.Context(), "other-session", other.ID, 10)
	require.NoError(t, err)
	require.Empty(t, page)
}
