package gamedata

import "github.com/go-pantheon/roma/gen/gamedata/base"

func Load(dir string) {
	ready := false
	defer func() {
		if !ready {
			resetLoadedGlobals()
		}
	}()
	loadGen(dir)
	if err := validateResourceTables(); err != nil {
		panic(err)
	}
	if err := validateRechargeProducts(); err != nil {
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

func resetLoadedGlobals() {
	heroBaseDatas = &HeroBaseDatas{}
	heroConstantData = nil
	heroLevelDatas = &HeroLevelDatas{}
	heroSkillDatas = &HeroSkillDatas{}
	propertyAttributeData = nil
	propertyFormulaDatas = &PropertyFormulaDatas{}
	rechargeProductDatas = &RechargeProductDatas{}
	resourceConstantData = nil
	resourceItemDatas = &ResourceItemDatas{}
	resourceRadioDatas = &ResourceRadioDatas{}
	resourcePackDatas = &ResourcePackDatas{}

	base.HeroBaseDataBaseGens = nil
	base.HeroLevelDataBaseGens = nil
	base.HeroSkillDataBaseGens = nil
	base.PropertyFormulaDataBaseGens = nil
	base.RechargeProductDataBaseGens = nil
	base.ResourceItemDataBaseGens = nil
	base.ResourcePackDataBaseGens = nil
	base.ResourceRadioDataBaseGens = nil
	base.HeroConstantDataBaseGen = nil
	base.PropertyAttributeDataBaseGen = nil
	base.ResourceConstantDataBaseGen = nil
}
