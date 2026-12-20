package sender

import (
	"errors"
	"io"
	"net/textproto"
	"testing"
)

func TestDATAResult(t *testing.T) {
	if err := dataResult(nil); err != nil {
		t.Fatal(err)
	}
	if err := dataResult(io.ErrUnexpectedEOF); !errors.Is(err, ErrDeliveryUncertain) {
		t.Fatalf("lost acknowledgement: %v", err)
	}
	for _, code := range []int{451, 553} {
		reply := &textproto.Error{Code: code, Msg: "not accepted"}
		if err := dataResult(reply); !errors.Is(err, reply) || errors.Is(err, ErrDeliveryUncertain) {
			t.Fatalf("explicit %d rejection: %v", code, err)
		}
	}
}
