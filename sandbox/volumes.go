package sandbox

// VolumeLeftError says that Down left, or may have left, an unnamed volume of a sandbox. Nothing uses that volume any more.
type VolumeLeftError struct{ Err error }

func (e *VolumeLeftError) Error() string { return e.Err.Error() }
func (e *VolumeLeftError) Unwrap() error { return e.Err }

// OnlyVolumesLeft reports whether err, from Down, says that volumes are left and nothing else: each error joined in it is a
// *VolumeLeftError. The sandbox is gone then, so a caller warns and goes on. It is false for no error.
func OnlyVolumesLeft(err error) bool {
	switch e := err.(type) {
	case nil:
		return false
	case *VolumeLeftError:
		return true
	case interface{ Unwrap() []error }:
		all := e.Unwrap()
		for _, one := range all {
			if !OnlyVolumesLeft(one) {
				return false
			}
		}
		return len(all) > 0
	case interface{ Unwrap() error }:
		return OnlyVolumesLeft(e.Unwrap())
	}
	return false
}
