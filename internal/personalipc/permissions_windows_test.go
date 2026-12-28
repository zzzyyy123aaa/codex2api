package personalipc

import (
	"errors"
	"golang.org/x/sys/windows"
	"testing"
)

func TestPersonalOAuthSecretACL(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	path := testPrivateFile(t)
	for _, tc := range []struct {
		name, extra string
		valid       bool
	}{
		{"owner", "", true},
		{"trusted", "(A;;FA;;;SY)(A;;FA;;;BA)", true},
		{"everyone", "(A;;FR;;;WD)", false},
		{"users", "(A;;FR;;;BU)", false},
		{"authenticated", "(A;;FR;;;AU)", false},
		{"other", "(A;;FR;;;S-1-5-21-1-2-3-9999)", false},
		{"other_write", "(A;;FW;;;WD)", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")" + tc.extra)
			if err != nil {
				t.Fatal(err)
			}
			dacl, _, err := sd.DACL()
			if err != nil {
				t.Fatal(err)
			}
			if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
				windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
				nil, nil, dacl, nil); err != nil {
				t.Fatal(err)
			}
			data, err := ReadSecret(path)
			if tc.valid {
				if err != nil || string(data) != "fixture" {
					t.Fatal("trusted ACL rejected", err)
				}
			} else if !errors.Is(err, ErrChannel) || len(data) != 0 {
				t.Fatal("insecure ACL accepted")
			}
		})
	}
}
