//go:build lambdatestlink && lambdatestlinkseam

package testlink

// PrepareAttempt writes one attempt's files under dir as a launch does, and
// returns a func that closes the guest listener. It exists only for composed
// tests that read the files with the guest's own readers.
func (d *Daemon) PrepareAttempt(req Request, code []byte, dir, tap, mac, ip string) (func() error, error) {
	_, _, ln, err := d.prepare(req, code, dir, tap, mac, ip)
	if err != nil {
		return nil, err
	}
	return ln.Close, nil
}
