//go:build windows

package session

func (p *proc) foregroundProcess() ([]string, string, bool) {
	return nil, "", false
}
