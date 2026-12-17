package relay

// fakeKeySet is a key set fresh enough to admit, or not, as the test sets
// it.
type fakeKeySet struct {
	admits bool
}

// admitsNewSessions is what Server.AdmitsNewSessions is set to.
func (f *fakeKeySet) admitsNewSessions() bool { return f.admits }
