package mcp

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/family-tab/internal/ledger"
	"github.com/zekihan/family-tab/internal/protocol"
	"github.com/zekihan/family-tab/internal/store"
	"github.com/zekihan/family-tab/internal/syncsvc"
)

// closedService returns a service whose ledger database is already closed, so
// every store call fails with an internal driver error.
func closedService(t *testing.T) *service {
	t.Helper()

	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}

	svc := &service{ledger: syncsvc.New(st, time.Now), now: time.Now}

	err = st.Close()
	if err != nil {
		t.Fatal(err)
	}

	return svc
}

func expectSanitized(t *testing.T, err error) {
	t.Helper()

	if err == nil {
		t.Fatal("expected an error")
	}

	for _, leaked := range []string{"sql:", "sqlite", "database is closed"} {
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("tool error %q leaks internal detail %q", err.Error(), leaked)
		}
	}
}

func TestToolErrorsHideInternalErrors(t *testing.T) {
	t.Parallel()

	svc := closedService(t)

	_, _, err := svc.listPeople(t.Context(), nil, emptyInput{})
	expectSanitized(t, err)

	_, _, err = svc.recordPayment(t.Context(), nil, recordPaymentInput{
		PersonID: "person", Amount: "10", PaidOn: "", Note: "",
	})
	expectSanitized(t, err)

	target := &undoTarget{
		record: nil, recordType: ledger.TypePayment, version: "create-op",
		source: ledger.SourceAgent, summary: "payment",
	}
	expectSanitized(t, svc.checkUndo(t.Context(), target, "record"))
}

type interruptedReadback struct {
	ledgerService

	reads    int
	failures int
}

func (db *interruptedReadback) Snapshot(ctx context.Context) (*protocol.Snapshot, error) {
	db.reads++
	if db.reads > 1 && db.reads <= db.failures+1 {
		return nil, sql.ErrConnDone
	}

	snapshot, err := db.ledgerService.Snapshot(ctx)
	if err != nil {
		return nil, fmt.Errorf("read test snapshot: %w", err)
	}

	return snapshot, nil
}

func TestPaymentReadbackAfterCommit(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		failures int
	}{
		{"transient read failure", 1},
		{"both reads fail", 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			env := newHarness(t)
			env.setup()
			personID := env.addPerson("A", nil)
			env.addAppPurchase(personID, "Test item", 10000, "2026-11-01", "")
			before := env.snapshot()
			db := &interruptedReadback{ledgerService: env.svc, reads: 0, failures: test.failures}
			svc := &service{ledger: db, now: env.clock.Now}

			_, result, err := svc.recordPayment(t.Context(), nil, recordPaymentInput{
				PersonID: personID, Amount: "30", PaidOn: "", Note: "",
			})

			after := env.snapshot()
			if len(after.Payments) != 1 || after.Revision != before.Revision+1 {
				t.Fatalf("payments = %d, revision = %d", len(after.Payments), after.Revision)
			}

			paymentID := after.Payments[0].ID
			if test.failures == 1 {
				if err != nil || result.Payment.ID != paymentID ||
					result.Balance.LeftToPayMinor != 7000 {
					t.Fatalf("payment after read retry = %+v, %v", result, err)
				}
			} else {
				expectSanitized(t, err)

				for _, want := range []string{"was committed", paymentID, "Do not repeat"} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("tool error %q is missing %q", err, want)
					}
				}
			}

			_, balance, err := svc.getBalance(t.Context(), nil, personIDInput{PersonID: personID})
			if err != nil || balance.Balance.LeftToPayMinor != 7000 {
				t.Fatalf("balance after recovery = %+v, %v", balance, err)
			}
		})
	}
}
