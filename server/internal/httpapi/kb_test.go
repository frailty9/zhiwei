package httpapi

import (
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func TestIsKBTextFile(t *testing.T) {
	for _, name := range []string{"介绍.mdx", "docs/Guide.MDX", "v2/setup.MdX", "旧文档.md", "old.markdown", "notes.txt"} {
		if !isKBTextFile(name) {
			t.Errorf("应作为文本导入：%s", name)
		}
	}
	for _, name := range []string{"docs.mdx/index.js", "guide.mdx.exe", "example.jsx", "README", "archive.zip"} {
		if isKBTextFile(name) {
			t.Errorf("不应作为文本导入：%s", name)
		}
	}
}

func TestDecodeText(t *testing.T) {
	gbk, _ := simplifiedchinese.GBK.NewEncoder().String("充值方法：控制台")
	for in, want := range map[string]string{
		"\xef\xbb\xbf# 标题": "# 标题",
		"plain":            "plain",
		gbk:                "充值方法：控制台",
	} {
		if got, ok := decodeText([]byte(in)); !ok || got != want {
			t.Errorf("decodeText(%q) = %q %v, want %q", in, got, ok, want)
		}
	}
	if _, ok := decodeText([]byte{0xff, 0xfe, 0xfd}); ok {
		t.Error("乱码应识别失败")
	}
}
