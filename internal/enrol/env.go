package enrol

import (
	"fmt"
	"path/filepath"
)

// ComponentEnv is the device identity as a component receives it: who the
// device is, and where its credentials are. Paths go through "current", so a
// component that reads them on each connection sees a rotation without a
// restart; they are absolute because a component runs in its own directory.
func ComponentEnv(s Store, e *Enrolment) ([]string, error) {
	dir, err := filepath.Abs(s.Dir)
	if err != nil {
		return nil, err
	}
	abs := Store{Dir: dir}
	env := []string{
		"KEYSTONE_DEVICE_ID=" + e.Device,
		"KEYSTONE_TENANT=" + e.Tenant,
	}
	switch e.IdentityKind() {
	case KindToken:
		return append(env,
			"KEYSTONE_DEVICE_TOKEN_FILE="+abs.TokenPath(),
			"KEYSTONE_DEVICE_IDENTITY_FILE="+abs.IdentityPath()), nil
	case KindCertificate:
		return append(env,
			"KEYSTONE_DEVICE_CERT_FILE="+abs.CertPath(),
			"KEYSTONE_DEVICE_KEY_FILE="+abs.KeyPath(),
			"KEYSTONE_DEVICE_BROKER_CA_FILE="+abs.BrokerCAPath()), nil
	}
	return nil, fmt.Errorf("enrolment of unknown kind %q", e.IdentityKind())
}
