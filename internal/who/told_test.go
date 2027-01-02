package who

import (
	"regexp"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/ledger"
	"github.com/iRavenIO/muninn/internal/ledger/ledgertest"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/vor/tell"
)

// toldOf gives the acts of a book, each as its action with what changed, and proves that each is a record.
func toldOf(t *testing.T, b *ledgertest.Book) (acts, texts []string) {
	t.Helper()
	for _, a := range b.Acts() {
		text, err := ledgertest.Text(a.Event)
		require.NoError(t, err)
		act := a.Event.Action
		if change := regexp.MustCompile(`"(?:change|kind)":"(made|changed|ended|own|shared)"`).FindStringSubmatch(text); change != nil {
			act += " " + change[1]
		}
		if a.Err != nil {
			act += " failed"
		}
		acts, texts = append(acts, act), append(texts, text)
	}
	return acts, texts
}

// Who reaches a shared space changes only when the ledger can be told of it first, and so does what is erased.
func TestShared_ToldToTheLedger(t *testing.T) {
	w := newShared(t)
	b := &ledgertest.Book{}
	w.g.Ledger = ledger.Ledger{Teller: b, Installation: "tnt_one"}
	ctx := credential.With(t.Context(), w.admin)
	row, err := w.g.AddShared(ctx, w.admin, named("a name", false, []string{w.a}, nil))
	require.NoError(t, err)

	title := "another name"
	row, err = w.g.ChangeShared(ctx, w.admin, row.ID, domain.SharedRequest{Version: row.Version, Name: &title})
	require.NoError(t, err)
	acts, _ := toldOf(t, b)
	require.Equal(t, []string{"library.shared made"}, acts, "what a space is called is no act")

	everyone := true
	wider := domain.SharedRequest{Version: row.Version, Everyone: &everyone}
	b.Refuse = errs.New(tell.NotRecorded)
	_, err = w.g.ChangeShared(ctx, w.admin, row.ID, wider)
	refused(t, err, tell.NotRecorded)
	refused(t, w.g.RemoveShared(ctx, w.admin, row.ID), tell.NotRecorded)
	require.Equal(t, row, w.table.Held(row.ID), "what cannot be recorded is not done")
	_, err = w.g.AddShared(ctx, w.admin, named("third", true, nil, nil))
	refused(t, err, tell.NotRecorded)
	rows, err := w.g.SharedList(ctx)
	require.NoError(t, err)
	i := slices.IndexFunc(rows, func(r domain.SharedRow) bool { return r.Name == "third" })
	require.True(t, rows[i].Making, "nobody reaches it")
	b.Refuse = nil

	_, err = w.g.ChangeShared(ctx, w.admin, row.ID, wider)
	require.NoError(t, err)
	// The store fails after the row: the space is closed, and nobody knows whether the header went.
	w.mem.down = true
	require.Error(t, w.g.RemoveShared(ctx, w.admin, row.ID))
	w.mem.down = false
	require.NoError(t, w.g.RemoveShared(ctx, w.admin, row.ID))
	require.NoError(t, w.g.RemoveShared(ctx, w.admin, row.ID))
	acts, texts := toldOf(t, b)
	require.Equal(t, []string{"library.shared made", "library.shared changed", "library.shared ended", "erased shared"}, acts)
	for _, text := range texts {
		require.Contains(t, text, row.ID)
		require.Contains(t, text, w.admin.User)
		require.NotContains(t, text, "name")
	}
	require.Contains(t, texts[0], w.a)
	require.Contains(t, texts[1], `"everyone":true`)
}

// A user who was deleted keeps the space until the ledger can be told that it goes.
func TestUserDeleted_ToldToTheLedger(t *testing.T) {
	w := newShared(t)
	b := &ledgertest.Book{Refuse: errs.New(tell.NotRecorded)}
	w.g.Ledger = ledger.Ledger{Teller: b, Installation: "tnt_one"}
	u := w.user()
	w.filled(u, "text")
	delete(w.users.m, u)
	require.NoError(t, w.g.UserDeleted(t.Context(), deletedMessage(t, map[string]any{"user": u})))
	require.Contains(t, w.mem.objects, "u/"+u+"/space")
	b.Refuse = nil
	left := len(w.mem.under(u)) - 1
	require.NoError(t, w.g.UserDeleted(t.Context(), deletedMessage(t, map[string]any{"user": u})))
	require.NoError(t, w.g.forgetUser(t.Context(), u), "a repeat finds no header and is no act")
	require.NotContains(t, w.mem.objects, "u/"+u+"/space")
	acts, texts := toldOf(t, b)
	require.Equal(t, []string{"erased own"}, acts)
	require.Contains(t, texts[0], `"objects":`+string(rune('0'+left)))
	require.Contains(t, texts[0], `"kind":"system"`)
}
