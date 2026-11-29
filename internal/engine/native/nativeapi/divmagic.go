package nativeapi

// MagicS32 returns the magic number and shift of signed 32-bit division by d, |d| at least 2 (Warren,
// "Hacker's Delight", figure 10-1).
func MagicS32(d int32) (int32, uint) {
	const two31 = uint32(1) << 31
	ad := uint32(d)
	if d < 0 {
		ad = -ad
	}
	t := two31 + uint32(d)>>31
	anc := t - 1 - t%ad
	p := 31
	q1, r1 := two31/anc, two31-two31/anc*anc
	q2, r2 := two31/ad, two31-two31/ad*ad
	for {
		p++
		q1, r1 = 2*q1, 2*r1
		if r1 >= anc {
			q1, r1 = q1+1, r1-anc
		}
		q2, r2 = 2*q2, 2*r2
		if r2 >= ad {
			q2, r2 = q2+1, r2-ad
		}
		delta := ad - r2
		if !(q1 < delta || q1 == delta && r1 == 0) {
			break
		}
	}
	m := int32(q2 + 1)
	if d < 0 {
		m = -m
	}
	return m, uint(p - 32)
}
