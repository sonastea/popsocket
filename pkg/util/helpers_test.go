package util_test

import (
	"testing"

	"github.com/sonastea/popsocket/pkg/testutil"
	"github.com/sonastea/popsocket/pkg/util"
)

func TestDecodeCookie(t *testing.T) {
	signed, err := testutil.CreateSignedCookie("sid", "secret")
	if err != nil {
		t.Fatal(err)
	}
	if sid, err := util.DecodeCookie(signed, "secret"); err != nil || sid != "sid" {
		t.Errorf("signed cookie = %q, %v", sid, err)
	}
	for name, cookie := range map[string]string{
		"unsigned": "sid", "without signature": "s:sid", "wrong signature": "s:sid.c2lk",
	} {
		if sid, err := util.DecodeCookie(cookie, "secret"); err == nil {
			t.Errorf("%s cookie was accepted as %q", name, sid)
		}
	}
	if _, err := util.DecodeCookie(signed, "another secret"); err == nil {
		t.Error("cookie signed with another secret was accepted")
	}
}
