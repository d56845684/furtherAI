package dlp

import "testing"

func TestMaskText(t *testing.T) {
	cases := []struct {
		in, level, want string
		n               int
	}{
		{"身分證A123456789，電話0912-345-678", Internal, "身分證***，電話0912-345-678", 1},
		{"身分證A123456789，電話0912-345-678", Confidential, "身分證***，電話***", 2},
		{"卡號 4111 1111 1111 1111 到期", Internal, "卡號 *** 到期", 1},
		{"訂單 1234567890123456 已出貨", Internal, "訂單 1234567890123456 已出貨", 0}, // fails Luhn → not a card
		{"洽 hr@example.com", Internal, "洽 hr@example.com", 0},
		{"洽 hr@example.com", Confidential, "洽 ***", 1},
		{"居留證 A800000014", Public, "居留證 ***", 1},
		{"id a123456789 lower", Internal, "id a123456789 lower", 0},
	}
	for _, c := range cases {
		got, n := MaskText(c.in, c.level)
		if got != c.want || n != c.n {
			t.Errorf("%q @%s → %q (%d), want %q (%d)", c.in, c.level, got, n, c.want, c.n)
		}
	}
}

func TestMaskAny(t *testing.T) {
	type row struct {
		Name string `json:"name"`
		Note string `json:"note"`
	}
	v, n := MaskAny([]row{{"王小明", "A123456789"}, {"x", "0912345678"}}, Internal)
	rows := v.([]any)
	if n != 1 || rows[0].(map[string]any)["note"] != Mask || rows[1].(map[string]any)["note"] != "0912345678" {
		t.Fatalf("%v %d", v, n)
	}
}
