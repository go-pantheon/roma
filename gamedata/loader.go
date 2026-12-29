package gamedata

func Load(dir string) {
	ready := false
	defer func() {
		if !ready {
			heroConstantData = nil
			heroBaseDatas = &HeroBaseDatas{}
			heroLevelDatas = &HeroLevelDatas{}
			resourceItemDatas = &ResourceItemDatas{}
			resourcePackDatas = &ResourcePackDatas{}
			resourceRadioDatas = &ResourceRadioDatas{}
		}
	}()
	loadGen(dir)
	if err := validateResourceTables(); err != nil {
		panic(err)
	}
	if err := validateResourcePacks(); err != nil {
		panic(err)
	}
	if err := heroConstantData.validate(); err != nil {
		panic(err)
	}
	if err := validateHeroLevels(); err != nil {
		panic(err)
	}
	ready = true
}
