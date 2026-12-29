package gamedata

func Load(dir string) {
	loadGen(dir)
	if err := heroConstantData.validate(); err != nil {
		heroConstantData = nil
		panic(err)
	}
}
