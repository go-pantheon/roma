package gamedata

import "github.com/go-pantheon/roma/pkg/zerrors"

// Prizes contains items, packs, or both.
type Prizes struct {
	items *ItemPrizes
	packs *PackPrizes
}

func TryNewPrizes(items *ItemPrizes, packs *PackPrizes) (*Prizes, error) {
	p := &Prizes{items: items, packs: packs}
	if err := p.Validate(); err != nil {
		return nil, err
	}

	return p, nil
}

// Validate requires at least one prize and checks every entry against the loaded catalog.
func (p *Prizes) Validate() error {
	if p == nil || (p.items.IsEmpty() && p.packs.IsEmpty()) {
		return zerrors.ErrEmptyPrize
	}
	if err := p.items.validate(); err != nil {
		return err
	}

	return p.packs.validate()
}

// Merge returns a new total, or nil if any input is invalid.
func (p *Prizes) Merge(others ...*Prizes) *Prizes {
	items := make([]*ItemPrizes, 0, len(others)+1)
	packs := make([]*PackPrizes, 0, len(others)+1)
	for _, group := range append([]*Prizes{p}, others...) {
		if group.Validate() != nil {
			return nil
		}
		if !group.items.IsEmpty() {
			items = append(items, group.items)
		}
		if !group.packs.IsEmpty() {
			packs = append(packs, group.packs)
		}
	}

	return &Prizes{items: mergeItems(items), packs: mergePacks(packs)}
}

func (p *Prizes) Walk(itemFunc func(itemPrize *ItemPrize) (isContinue bool), packFunc func(packPrize *PackPrize) (isContinue bool)) {
	if itemFunc != nil {
		for _, item := range p.ItemPrizes() {
			if !itemFunc(item) {
				break
			}
		}
	}

	if packFunc != nil {
		for _, pack := range p.PackPrizes() {
			if !packFunc(pack) {
				break
			}
		}
	}
}

func (p *Prizes) ItemPrizes() []*ItemPrize {
	if p == nil {
		return nil
	}
	return p.items.Items()
}

func (p *Prizes) PackPrizes() []*PackPrize {
	if p == nil {
		return nil
	}
	return p.packs.Packs()
}

func clonePrizes[T any](src []*T) []*T {
	dst := make([]*T, len(src))
	for i, prize := range src {
		if prize != nil {
			copyPrize := *prize
			dst[i] = &copyPrize
		}
	}
	return dst
}
