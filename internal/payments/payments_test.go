package payments

import (
	"math/big"
	"net/url"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"https://Seller.Example/paid?x=1":   "https://seller.example",
		"https://seller.example:443/paid":   "https://seller.example",
		"https://seller.example:8443/paid":  "https://seller.example:8443",
		"http://127.0.0.1:4021/paid":        "http://127.0.0.1:4021",
		"http://seller.example:80/":         "http://seller.example",
		"https://[2606:4700::1111]/x":       "https://[2606:4700::1111]",
		"https://[2606:4700::1111]:8443/x":  "https://[2606:4700::1111]:8443",
		"HTTPS://seller.example/a/b/../c#f": "https://seller.example",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := Origin(u); got != want {
			t.Errorf("Origin(%s) = %s, want %s", raw, got, want)
		}
	}
}

func TestSettlementRef(t *testing.T) {
	var nonce [32]byte
	nonce[31] = 0xab
	got := SettlementRef(big.NewInt(80002), common.HexToAddress("0x00000000000000000000000000000000000000AA"), nonce)
	want := "eip3009:80002:0x00000000000000000000000000000000000000aa:0x00000000000000000000000000000000000000000000000000000000000000ab"
	if got != want {
		t.Fatalf("SettlementRef = %s, want %s", got, want)
	}
}
