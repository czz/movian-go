package core

// slesObjects are the OpenSL ES handles of one decoder. eif belongs to
// the engine and lives as long as it; pif, vif, bif and the sample count die
// with player.
// Generic so that the host tests can run the lifecycle without cgo.
type slesObjects[Obj comparable, Engine, Play, Volume, Queue any] struct {
	engine, mixer Obj
	eif           Engine
	player        Obj
	pif           Play
	vif           Volume
	bif           Queue

	// samplesSent counts what this player was given. Its position starts
	// at 0, so a count left from the old player would read as delay.
	samplesSent int64
}

// dropPlayer destroys the player and forgets its interfaces.
func (s *slesObjects[Obj, Engine, Play, Volume, Queue]) dropPlayer(destroy func(Obj)) {
	var none Obj
	if s.player == none {
		return
	}
	destroy(s.player)
	*s = slesObjects[Obj, Engine, Play, Volume, Queue]{
		engine: s.engine, mixer: s.mixer, eif: s.eif,
	}
}

// close destroys everything, also what a failed start left behind.
func (s *slesObjects[Obj, Engine, Play, Volume, Queue]) close(destroy func(Obj)) {
	var none Obj
	s.dropPlayer(destroy)
	for _, o := range []Obj{s.mixer, s.engine} {
		if o != none {
			destroy(o)
		}
	}
	*s = slesObjects[Obj, Engine, Play, Volume, Queue]{}
}
