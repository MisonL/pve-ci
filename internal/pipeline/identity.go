// Identity 闭合哈希（spec D8）：preKey 构建前可算（绑定工作树快照而非 HEAD），
// fullKey 追加产物与构建环境，identity 再加 stage manifest 与 PVE 环境。
// 序列化采用长度前缀，避免字段拼接歧义。
package pipeline

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
)

type IdentityInputs struct {
	GitHead          string
	TrackedDiff      string
	WorktreeSnapshot string
	StageManifestSHA string
	CIJSONRaw        []byte
	CLIVersion       string
	GuestScriptsSHA  string
	TemplateDigest   string
	PVEVersion       string
	MachineType      string
	BuildEnvSHA      string
	ProductsSHA      string
}

func writeField(h hash.Hash, s string) {
	fmt.Fprintf(h, "%d:", len(s))
	h.Write([]byte(s))
}

func writeFieldB(h hash.Hash, b []byte) {
	fmt.Fprintf(h, "%d:", len(b))
	h.Write(b)
}

// Compute 返回 (preKey, fullKey, identity)。
func Compute(in IdentityInputs) (string, string, string) {
	pre := sha256.New()
	writeField(pre, "preKey/v1")
	writeField(pre, in.GitHead)
	writeField(pre, in.TrackedDiff)
	writeField(pre, in.WorktreeSnapshot)
	writeFieldB(pre, in.CIJSONRaw)
	writeField(pre, in.CLIVersion)
	writeField(pre, in.GuestScriptsSHA)
	writeField(pre, in.TemplateDigest)
	preKey := hex.EncodeToString(pre.Sum(nil))

	full := sha256.New()
	writeField(full, "fullKey/v1")
	writeField(full, preKey)
	writeField(full, in.ProductsSHA)
	writeField(full, in.BuildEnvSHA)
	fullKey := hex.EncodeToString(full.Sum(nil))

	idh := sha256.New()
	writeField(idh, "identity/v1")
	writeField(idh, in.GitHead)
	writeField(idh, in.TrackedDiff)
	writeField(idh, in.WorktreeSnapshot)
	writeField(idh, in.StageManifestSHA)
	writeFieldB(idh, in.CIJSONRaw)
	writeField(idh, in.CLIVersion)
	writeField(idh, in.GuestScriptsSHA)
	writeField(idh, in.TemplateDigest)
	writeField(idh, in.PVEVersion)
	writeField(idh, in.MachineType)
	writeField(idh, in.BuildEnvSHA)
	return preKey, fullKey, hex.EncodeToString(idh.Sum(nil))
}
