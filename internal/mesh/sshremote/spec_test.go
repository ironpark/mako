package sshremote

import (
	"reflect"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

// A host tested or installed on through the daemon is the one saved: every
// field a host has, those added later included, comes out as it went in.
func TestHostSpecCarriesEveryField(t *testing.T) {
	t.Parallel()
	var h config.SSHHost
	v := reflect.ValueOf(&h).Elem()
	for i := range v.NumField() {
		name, f := v.Type().Field(i).Name, v.Field(i)
		switch f.Interface().(type) {
		case string:
			f.SetString("the " + name)
		case int:
			f.SetInt(2222)
		case []string:
			f.Set(reflect.ValueOf([]string{"-o", "ProxyCommand=nc %h %p"}))
		case bool:
			if name != "Disabled" { // of the saved entry alone
				f.SetBool(true)
			}
		default:
			t.Fatalf("SSHHost.%s is of a kind this test does not fill", name)
		}
	}
	if got := HostOf(HostSpec(h)); !reflect.DeepEqual(got, h) {
		t.Fatalf("got  %+v\nwant %+v", got, h)
	}
}
