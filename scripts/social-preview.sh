#!/usr/bin/env bash
# 生成 GitHub Social preview（1280x640）。GitHub 只在网页上开放这个上传，没有 REST 端点，
# 所以产物要能随时重做：改文案就改这里，跑一次，再去
# Settings -> General -> Social preview 上传 docs/assets/social-preview.png。
#
# 图上的命令与耗时取自 2026-12-25 升级 v0.1.0 后的真机验收 run
# （20261225T004558-hellowin-ce508eac：build 2s / boot 72s / steps 52s / teardown 14s，
# VM 与 ISO 均已回收）。别把它当装饰改成语义对不上的数字——首屏那张图也是事实陈述。
#
# 重跑会改变文件哈希但不改变像素（ImageMagick 往 PNG 里写了 tIME 时间戳），
# 所以别拿 `git diff` 的哈希变化当回归，要比内容就用 `magick compare -metric AE`。
set -euo pipefail
cd "$(dirname "$0")/.."

SERIF="/System/Library/Fonts/Supplemental/Georgia.ttf"
MONO="/System/Library/Fonts/Supplemental/Andale Mono.ttf"
for f in "$SERIF" "$MONO"; do
	[ -r "$f" ] || { echo "social-preview: 缺字体 $f（本脚本按 macOS 系统字体写）" >&2; exit 1; }
done
command -v magick >/dev/null || { echo "social-preview: 需要 ImageMagick（magick）" >&2; exit 1; }

out="docs/assets/social-preview.png"
mkdir -p docs/assets

CREAM='#f7f4ee'; INK='#2b2622'; MUTED='#6d645c'; CORAL='#b85a3d'; PANEL='#241f1c'
magick -size 1280x640 xc:"$CREAM" \
	-draw "fill $CORAL rectangle 0,0 10,640" \
	-draw "fill $PANEL rectangle 660,110 1220,540" \
	-stroke none -fill "$INK" -font "$SERIF" -pointsize 84 -annotate +80+196 'pve-ci' \
	-fill "$MUTED" -font "$SERIF" -pointsize 28 -annotate +82+250 'Self-hosted CI that boots' \
	-fill "$MUTED" -font "$SERIF" -pointsize 28 -annotate +82+290 'a fresh Windows VM per run,' \
	-fill "$MUTED" -font "$SERIF" -pointsize 28 -annotate +82+330 'on Proxmox VE.' \
	-fill "$CORAL" -font "$SERIF" -pointsize 28 -annotate +82+404 'One-shot environment.' \
	-fill "$CORAL" -font "$SERIF" -pointsize 28 -annotate +82+444 'Reproducible verdict.' \
	-fill "$MUTED" -font "$MONO" -pointsize 21 -annotate +82+520 'github.com/MisonL/pve-ci' \
	-fill '#cfc6bc' -font "$MONO" -pointsize 21 -annotate +692+170 '$ pve-ci config list' \
	-fill '#cfc6bc' -font "$MONO" -pointsize 21 -annotate +692+206 '$ pve-ci snapshot upload' \
	-fill '#cfc6bc' -font "$MONO" -pointsize 21 -annotate +692+242 '$ pve-ci run submit' \
	-fill '#cfc6bc' -font "$MONO" -pointsize 21 -annotate +692+278 '$ pve-ci run wait' \
	-fill "$CORAL" -font "$MONO" -pointsize 22 -annotate +692+352 'verdict  passed' \
	-fill '#cfc6bc' -font "$MONO" -pointsize 21 -annotate +692+390 'build 2s    boot 72s' \
	-fill '#cfc6bc' -font "$MONO" -pointsize 21 -annotate +692+426 'steps 52s   teardown 14s' \
	-fill '#8f857b' -font "$MONO" -pointsize 21 -annotate +692+486 'VM destroyed, ISO removed' \
	"$out"

# 尺寸写错 GitHub 会静默裁切，这里直接判死。
# 不用 `read`：identify 的 -format 不带行尾换行，read 会以 EOF 返回非零，set -e 下等于脚本自杀。
size=$(magick identify -format '%w %h' "$out")
[ "$size" = "1280 640" ] || { echo "social-preview: 期望 1280x640，得到 ${size}" >&2; exit 1; }
echo "social-preview: wrote $out (1280x640)"
