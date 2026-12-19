package config

import (
	"strings"
	"testing"
)

// 配置面的两个一致性约束（复评 B-P3）：
//  1. queueDeadline：0 表示「不限排队上限」，负值非法。配置文件与 --queue-deadline
//     必须同一口径——此前配置写不了 0（config.Load 直接拒），flag 写负值却静默变成不限。
//  2. maxSourceBytes 不得超过快照解包硬上限（source.DefaultLimits 的总量上限），
//     否则上传能收下、到 worker 端才炸成 infra 失败。
func TestLoadAcceptsUnlimitedQueueDeadlineAndRejectsNegative(t *testing.T) {
	cfg, err := Load(writeConfig(t, strings.Replace(fullJSON, `"sshPort": 8164,`, `"sshPort": 8164, "queueDeadline": "0s",`, 1)))
	if err != nil {
		t.Fatalf("queueDeadline 0s must be accepted (unlimited): %v", err)
	}
	if cfg.QueueDeadline != 0 {
		t.Fatalf("queueDeadline = %s, want 0 (unlimited)", cfg.QueueDeadline)
	}
	if _, err := Load(writeConfig(t, strings.Replace(fullJSON, `"sshPort": 8164,`, `"sshPort": 8164, "queueDeadline": "-5m",`, 1))); err == nil {
		t.Fatal("negative queueDeadline must be rejected")
	}
}

func TestLoadRejectsMaxSourceBytesAboveUnpackLimit(t *testing.T) {
	within := int64(400) << 20
	cfg, err := Load(writeConfig(t, strings.Replace(fullJSON, `"sshPort": 8164,`,
		`"sshPort": 8164, "maxSourceBytes": `+itoa(within)+`,`, 1)))
	if err != nil {
		t.Fatalf("maxSourceBytes 400MiB should load: %v", err)
	}
	if cfg.MaxSourceBytes != within {
		t.Fatalf("maxSourceBytes = %d, want %d", cfg.MaxSourceBytes, within)
	}
	if _, err := Load(writeConfig(t, strings.Replace(fullJSON, `"sshPort": 8164,`,
		`"sshPort": 8164, "maxSourceBytes": `+itoa(600<<20)+`,`, 1))); err == nil {
		t.Fatal("maxSourceBytes above the unpack limit must be rejected")
	}
}

func itoa(v int64) string {
	b := []byte{}
	if v == 0 {
		return "0"
	}
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}
