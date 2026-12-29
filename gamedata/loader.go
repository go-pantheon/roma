package gamedata

func Load(dir string) {
	ready := false
	defer func() {
		if !ready {
			heroConstantData = nil
			heroBaseDatas = &HeroBaseDatas{}
			heroLevelDatas = &HeroLevelDatas{}
		}
	}()
	loadGen(dir)
	if err := heroConstantData.validate(); err != nil {
		panic(err)
	}
	if err := validateHeroLevels(); err != nil {
		panic(err)
	}
	ready = true
}
