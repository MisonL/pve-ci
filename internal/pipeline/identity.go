// Identity 闭合哈希（v3 §13.1 身份与环境指纹）：preKey 构建前可算（绑定工作树快照而非 HEAD），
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
	// Project 是租户边界：不同项目即使上传字节相同的 ci.json 与快照，也不得互借结果缓存
	// （否则 A 的通过会让 B 跳过回归，并把自己的 run id 泄漏给 B）。
	Project          string
	GitHead          string
	TrackedDiff      string
	WorktreeSnapshot string
	StageManifestSHA string
	CIJSONRaw        []byte
	CLIVersion       string
	GuestScriptsSHA  string
	// TemplateSelect 是模板的逻辑选择（spec §13.1）：一期按 VMID 选模板，形如 "vmid:899"。
	// preKey 只绑它，不绑解析后的 TemplateDigest，这样构建缓存按 preKey 可跨集群复用，
	// 而结果缓存仍随模板内容（摘要进 envFingerprint）变化失效。
	TemplateSelect string
	// TemplateDigest 是模板 qm 配置的内容摘要（执行期经 QmConfig 解析得到），只进 envFingerprint。
	TemplateDigest string
	PVEVersion     string
	MachineType    string
	CPUModel       string
	VMConfigSHA    string
	BuildEnvSHA    string
	ProductsSHA    string
}

// TemplateSelect 渲染一期（按 VMID 选择）的模板逻辑选择串。
func TemplateSelect(vmid int) string {
	return fmt.Sprintf("vmid:%d", vmid)
}

func writeField(h hash.Hash, s string) {
	fmt.Fprintf(h, "%d:", len(s))
	h.Write([]byte(s))
}

func writeFieldB(h hash.Hash, b []byte) {
	fmt.Fprintf(h, "%d:", len(b))
	h.Write(b)
}

// EnvFingerprint 是执行环境的闭合哈希（spec §13.1）：
// 模板摘要 + PVE/QEMU 版本 + machine type + CPU 型号 + VM 配置摘要。
// 结果缓存必须绑定它，否则 PVE 升级或机器类型变化后旧绿仍会命中。
func EnvFingerprint(in IdentityInputs) string {
	h := sha256.New()
	writeField(h, "envFingerprint/v1")
	writeField(h, in.TemplateDigest)
	writeField(h, in.PVEVersion)
	writeField(h, in.MachineType)
	writeField(h, in.CPUModel)
	writeField(h, in.VMConfigSHA)
	return hex.EncodeToString(h.Sum(nil))
}

// Compute 返回 (preKey, fullKey, identity)。
func Compute(in IdentityInputs) (string, string, string) {
	pre := sha256.New()
	writeField(pre, "preKey/v1")
	writeField(pre, in.Project)
	writeField(pre, in.GitHead)
	writeField(pre, in.TrackedDiff)
	writeField(pre, in.WorktreeSnapshot)
	writeFieldB(pre, in.CIJSONRaw)
	writeField(pre, in.CLIVersion)
	writeField(pre, in.GuestScriptsSHA)
	writeField(pre, in.TemplateSelect)
	preKey := hex.EncodeToString(pre.Sum(nil))

	envFP := EnvFingerprint(in)
	full := sha256.New()
	writeField(full, "fullKey/v2")
	writeField(full, preKey)
	writeField(full, in.ProductsSHA)
	writeField(full, envFP)
	writeField(full, in.BuildEnvSHA)
	fullKey := hex.EncodeToString(full.Sum(nil))

	idh := sha256.New()
	writeField(idh, "identity/v2")
	writeField(idh, fullKey)
	writeField(idh, in.StageManifestSHA)
	return preKey, fullKey, hex.EncodeToString(idh.Sum(nil))
}
