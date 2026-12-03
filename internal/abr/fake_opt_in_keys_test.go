package abr

import (
	"github.com/qumo-dev/gomoqt/moqt"

	"github.com/qumo-dev/qumo/token"
)

// fakeOptInKeys names kid as holding every opt-in; an empty kid holds none.
type fakeOptInKeys struct {
	kid string
}

var _ optInKeys = fakeOptInKeys{}

func (f fakeOptInKeys) OptInKey(moqt.BroadcastPath, token.OptIn) (string, bool) {
	return f.kid, f.kid != ""
}
