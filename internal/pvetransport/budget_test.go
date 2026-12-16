package pvetransport

import (
	"context"
	"strings"
	"testing"
)

func TestReadBudgetCumulative(t *testing.T) {
	f := NewFake().
		On("FileReadAll", []byte("abcdef"), nil).
		On("FileReadAll", []byte("ghijkl"), nil)
	tr := NewReadBudget(f, 10)
	ctx := context.Background()
	if b, err := tr.FileReadAll(ctx, 903, `C:\ci\evidence\a.log`); err != nil || string(b) != "abcdef" {
		t.Fatalf("first read = %q, %v", b, err)
	}
	if _, err := tr.FileReadAll(ctx, 903, `C:\ci\evidence\b.log`); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("second read must exhaust budget, err=%v", err)
	}
}

func TestReadBudgetNilAndUnlimited(t *testing.T) {
	if NewReadBudget(nil, 10) != nil {
		t.Fatal("nil transport must stay nil")
	}
	f := NewFake().On("FileReadAll", []byte("x"), nil)
	if tr := NewReadBudget(f, 0); tr != f {
		t.Fatal("zero budget means no wrapping")
	}
}
