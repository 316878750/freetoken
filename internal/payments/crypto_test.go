package payments

import "testing"

func TestParseChainBlockNumber(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int64
		ok   bool
	}{
		{"20500000", 20500000, true},
		{"0x1393870", 0x1393870, true},
		{"0X10", 16, true},
		{" 123 ", 123, true},
		{"0", 0, true},
		{"", 0, false},
		{"xyz", 0, false},
		{"-5", 0, false},
		{"0xzz", 0, false},
	} {
		got, ok := parseChainBlockNumber(tc.raw)
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseChainBlockNumber(%q) = (%d, %v), want (%d, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestPickCryptoAmount(t *testing.T) {
	// $29 at 1.0 rate = 29_000_000 micro + offset 1.
	got, err := pickCryptoAmount(1_000_000, 29_000_000, map[string]bool{"29.000001": true})
	if err != nil || got != "29.000002" {
		t.Fatalf("pickCryptoAmount = %q, %v; want 29.000002", got, err)
	}
	if _, err := pickCryptoAmount(0, 1_000_000, nil); err == nil {
		t.Fatal("zero rate must be rejected")
	}
}
