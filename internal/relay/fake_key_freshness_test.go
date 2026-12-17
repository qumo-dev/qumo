package relay

// fakeKeyFreshness is a key set fresh enough to admit, or not, as the test
// sets it.
type fakeKeyFreshness struct {
	admits bool
}

var _ keyFreshness = (*fakeKeyFreshness)(nil)

func (f *fakeKeyFreshness) AdmitsNewSessions() bool { return f.admits }
