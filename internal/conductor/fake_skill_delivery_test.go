package conductor

// fakeSkillDelivery is Seams.NotifySupervisorSkill's test double: it records
// every digest it is asked to brief and reports err (when set) as a failure.
type fakeSkillDelivery struct {
	digests []string
	err     error
}

func (d *fakeSkillDelivery) notify(digest string) (bool, error) {
	d.digests = append(d.digests, digest)
	return d.err == nil, d.err
}
