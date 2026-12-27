package sshremote

import (
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// HostSpec is h as a front-end has its daemon test it or install on it:
// all of it but whether it is disabled, which is of its saved entry alone.
func HostSpec(h config.SSHHost) *protocol.SSHHostSpec {
	return &protocol.SSHHostSpec{
		Id:           h.ID,
		Name:         h.Name,
		Host:         h.Host,
		Port:         int32(h.Port),
		User:         h.User,
		IdentityFile: h.IdentityFile,
		ProxyJump:    h.ProxyJump,
		DefaultDir:   h.DefaultDir,
		Mode:         h.Mode,
		RemoteBinary: h.RemoteBinary,
		ExtraArgs:    h.ExtraArgs,
	}
}

// HostOf is the host HostSpec made spec of.
func HostOf(spec *protocol.SSHHostSpec) config.SSHHost {
	return config.SSHHost{
		ID:           spec.GetId(),
		Name:         spec.GetName(),
		Host:         spec.GetHost(),
		Port:         int(spec.GetPort()),
		User:         spec.GetUser(),
		IdentityFile: spec.GetIdentityFile(),
		ProxyJump:    spec.GetProxyJump(),
		DefaultDir:   spec.GetDefaultDir(),
		Mode:         spec.GetMode(),
		RemoteBinary: spec.GetRemoteBinary(),
		ExtraArgs:    spec.GetExtraArgs(),
	}
}
