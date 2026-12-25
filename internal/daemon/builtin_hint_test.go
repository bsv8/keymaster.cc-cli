package daemon

import (
	"os"
	"testing"
)

// 内置绑定提示只认经实际来源核对的入口：签名列表中的其他 URL 不得推断内置身份。
func TestBuiltinHintForVerifiedEntry(t *testing.T) {
	if err := os.Unsetenv("KEYMASTER_DEV_SERVICES"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEYMASTER_ENV", "")
	d := &Daemon{}
	cases := []struct {
		verifiedURL string
		want        string
	}{
		// 普通应用从非内置来源登录：即使其签名声明包含内置地址，实际入口不匹配则不认领。
		{"https://evil.example/", ""},
		{"https://evil.example/app", ""},
		// 实际入口精确命中内置配置（含规范化尾斜杠）才绑定。
		{"https://market-test.bsv8.com", "market"},
		{"https://market-test.bsv8.com/", "market"},
		{"https://name-test.bsv8.com/", "name"},
		// 同源不同路径不是内置精确入口。
		{"https://market-test.bsv8.com/other", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := d.builtinHintForVerifiedEntry("test", tc.verifiedURL); got != tc.want {
			t.Fatalf("verifiedURL %q: got %q want %q", tc.verifiedURL, got, tc.want)
		}
	}
}
