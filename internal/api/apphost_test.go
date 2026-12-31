package api_test

import (
	"strings"
	"testing"

	"petalbook.app/server/internal/apphost"
)

const androidPrint = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

// phoneOpts are the options of a server with an app for each kind of phone.
func phoneOpts(t *testing.T) accOpts {
	t.Helper()
	o := providersOpts()
	o.oauth = true
	var err error
	if o.apps, err = apphost.Parse("ABCDE12345.org.example.notes", []string{"org.example.notes:" + androidPrint}); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestTheHostNamesItsApps(t *testing.T) {
	t.Parallel()
	paths := []string{apphost.PathApple, apphost.PathAndroid, apphost.PathClients + "ios", apphost.PathCallback + "android"}
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		c := a.newClient("")
		for _, p := range paths {
			// Whatever sends the person or a phone's system there.
			if r := c.do("GET", p, nil, "Sec-Fetch-Site", "cross-site", "Origin", "https://idp.example.test"); r.code != 200 {
				t.Errorf("%s: %d %s", p, r.code, r.raw)
			}
		}
	})
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		for _, p := range paths {
			a.newClient("").do("GET", p, nil).want(t, 404, "not_found")
		}
	})
}

// A passkey used in the Android app comes from an origin that names the app's certificate.
func TestAPasskeyOfTheAndroidApp(t *testing.T) {
	t.Parallel()
	for name, o := range map[string]accOpts{"with the app": phoneOpts(t), "without": oa()} {
		eachAccounts(t, o, func(t *testing.T, a *acc) {
			a.setup("kazuha", pw)
			c := a.addUser("tang", pw, "member")
			key := newVKey(mustUserID(t, a, "tang"))
			key.rp.Origin = "android:apk-key-hash:ABEiM0RVZneImaq7zN3u_wARIjNEVWZ3iJmqu8zd7v8"
			r := c.register(t, key, "Phone")
			if name == "without" {
				if r.code < 400 {
					t.Fatalf("%s: %s", name, r.raw)
				}
				return
			}
			r.want(t, 201, "")
			a.newClient("").signInWithPasskey(t, key, "tang", "").want(t, 200, "")
			key.rp.Origin = strings.Replace(key.rp.Origin, "ABEi", "abEi", 1)
			if r := a.newClient("").signInWithPasskey(t, key, "tang", ""); r.code < 400 {
				t.Fatal("another app's origin is accepted")
			}
		})
	}
}
