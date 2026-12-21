package store

import "testing"

func TestGuessMobileMoney(t *testing.T) {
	for text, want := range map[string]string{
		"MTN 0771 234 567":    "mtn:0771234567",
		"+256751234567":       "airtel:0751234567",
		"airtel: 0771234567":  "airtel:0771234567",
		"0391234567":          "mtn:0391234567",
		"0201234567 (Airtel)": "airtel:0201234567",
		"256 772 000 000":     "mtn:0772000000",
	} {
		p, n, why := guessMobileMoney(text)
		if why != "" || p+":"+n != want {
			t.Errorf("%q = %s:%s (%s), want %s", text, p, n, why, want)
		}
	}
	for _, text := range []string{"ask the supervisor", "0771", "0461234567", ""} {
		if p, n, why := guessMobileMoney(text); why == "" {
			t.Errorf("%q was read as %s:%s", text, p, n)
		}
	}
}
