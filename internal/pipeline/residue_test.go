package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/MisonL/pve-ci/internal/pvetransport"
)

// storageFake 只覆写 PveshGet(PStorageContent)：按 storage 名返回各自 content。
type storageFake struct {
	pvetransport.Fake
	byStorage map[string]string
	calls     []string
}

func (s *storageFake) PveshGet(ctx context.Context, p pvetransport.PveshPath) ([]byte, error) {
	if p.Kind == pvetransport.PStorageContent {
		s.calls = append(s.calls, p.Storage)
		if c, ok := s.byStorage[p.Storage]; ok {
			return []byte(c), nil
		}
		return []byte("[]"), nil
	}
	return s.Fake.PveshGet(ctx, p)
}

func TestThinResidueFailsClosedOnUnparsableContent(t *testing.T) {
	if r := ThinResidue([]byte("qm: VM 912 does not exist"), 912, nil); r == "" {
		t.Fatal("unparsable storage content must not be treated as clean")
	}
}

func TestThinResidueVmidPatternIsAnchoredToDigits(t *testing.T) {
	content := []byte(`[{"volid":"local-lvm:vm-912-disk-0-import"},{"volid":"local-lvm:vm-9120-disk-0"}]`)
	if r := ThinResidue(content, 912, nil); r != "" {
		t.Fatalf("lookalike volids must not count as residue for 912: %q", r)
	}
	hit := []byte(`[{"volid":"local-lvm:vm-912-disk-10"}]`)
	if r := ThinResidue(hit, 912, nil); r == "" {
		t.Fatal("vm-912-disk-10 must be reported as residue")
	}
}

func TestThinResidueExplicitVolidMatchIsExact(t *testing.T) {
	content := []byte(`[{"volid":"local-lvm:vm-912-disk-0-clone","parent":"local-lvm:vm-912-disk-0"}]`)
	if r := ThinResidue(content, 913, []string{"local-lvm:vm-912-disk-0"}); r != "" {
		t.Fatalf("substring/parent reference must not count as volid match: %q", r)
	}
}

// 卷清单里的卷落在别的存储（不是 thin）上：只查 thin 就会漏判残留。
func TestResidueProofChecksEveryStorageNamedByVolids(t *testing.T) {
	f := &storageFake{byStorage: map[string]string{
		"local-lvm": `[]`,
		"data2":     `[{"volid":"data2:vm-912-disk-0"}]`,
	}}
	err := ResidueProof(context.Background(), f, "local-lvm", 912, []string{"data2:vm-912-disk-0"})
	if err == nil || !strings.Contains(err.Error(), "residue:data2:vm-912-disk-0") {
		t.Fatalf("residue on non-thin storage must be reported, got %v (queried %v)", err, f.calls)
	}
}

func TestResidueProofRejectsUnparseableVolid(t *testing.T) {
	f := &storageFake{}
	if err := ResidueProof(context.Background(), f, "local-lvm", 912, []string{"vm-912-disk-0"}); err == nil {
		t.Fatal("volid without storage prefix must be unproven, not skipped")
	}
}

func TestResidueProofCleanWhenAllStoragesClear(t *testing.T) {
	f := &storageFake{byStorage: map[string]string{"local-lvm": `[{"volid":"local-lvm:vm-100-disk-0"}]`}}
	if err := ResidueProof(context.Background(), f, "local-lvm", 912, []string{"local-lvm:vm-912-disk-0"}); err != nil {
		t.Fatalf("clean storages must pass: %v", err)
	}
}
