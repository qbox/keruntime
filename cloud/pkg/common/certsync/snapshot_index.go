package certsync

import "sort"

// sourceIndex keeps key order for a stable cursor and enough revision bounds
// to skip old/new ranges. It stores only current plans, not a revision log.
// A broadcast plan occurs once in the shared broadcast index, not per node.
type sourceIndex struct {
	plans []*sourcePlan
	spans []revisionSpan
}

type revisionSpan struct {
	min, max uint64
}

const sourceBlockSize = 16

func indexSources(plans []*sourcePlan) sourceIndex {
	index := sourceIndex{plans: plans}
	if len(plans) <= sourceBlockSize {
		return index
	}
	leaves := 1
	for leaves*sourceBlockSize < len(plans) {
		leaves *= 2
	}
	index.spans = make([]revisionSpan, 2*leaves)
	for i, p := range plans {
		index.spans[leaves+i/sourceBlockSize].include(revisionSpan{p.changed, p.changed})
	}
	for i := leaves - 1; i > 0; i-- {
		index.spans[i].include(index.spans[2*i])
		index.spans[i].include(index.spans[2*i+1])
	}
	return index
}

func (s *revisionSpan) include(other revisionSpan) {
	if other.min != 0 && (s.min == 0 || other.min < s.min) {
		s.min = other.min
	}
	if other.max > s.max {
		s.max = other.max
	}
}

func (s sourceIndex) firstBlock(index, start, end, from int, since, through uint64) int {
	span := s.spans[index]
	if end <= from || span.max <= since || span.min > through {
		return -1
	}
	if end-start == 1 {
		return start
	}
	mid := start + (end-start)/2
	if block := s.firstBlock(2*index, start, mid, from, since, through); block >= 0 {
		return block
	}
	return s.firstBlock(2*index+1, mid, end, from, since, through)
}

func (s sourceIndex) scan(since, through uint64, after SourceID) sourceScan {
	key := sourceKey{namespace: after.Namespace, name: after.Name}
	pos := sort.Search(len(s.plans), func(i int) bool { return key.less(s.plans[i].key) })
	return sourceScan{index: s, pos: pos, since: since, through: through}
}

type sourceScan struct {
	index          sourceIndex
	pos, blockEnd  int
	since, through uint64
}

func (s *sourceScan) next() *sourcePlan {
	if s.since >= s.through {
		return nil
	}
	for s.pos < len(s.index.plans) {
		if len(s.index.spans) != 0 && s.pos >= s.blockEnd {
			block := s.index.firstBlock(1, 0, len(s.index.spans)/2, s.pos/sourceBlockSize, s.since, s.through)
			if block < 0 {
				return nil
			}
			if start := block * sourceBlockSize; s.pos < start {
				s.pos = start
			}
			s.blockEnd = (block + 1) * sourceBlockSize
		}
		p := s.index.plans[s.pos]
		s.pos++
		if p.changed > s.since && p.changed <= s.through {
			return p
		}
	}
	return nil
}

func (s *Snapshot) indexRecipients() {
	s.all = indexSources(s.plans)
	var broadcast []*sourcePlan
	directed := make(map[string][]*sourcePlan)
	for _, p := range s.plans {
		for _, r := range p.routes {
			switch {
			case !r.NodeScoped:
				broadcast = appendSource(broadcast, p)
			case r.NodeName != "":
				directed[r.NodeName] = appendSource(directed[r.NodeName], p)
			}
		}
	}
	s.broadcast = indexSources(broadcast)
	s.directed = make(map[string]sourceIndex, len(directed))
	for node, plans := range directed {
		s.directed[node] = indexSources(plans)
	}
}

func appendSource(plans []*sourcePlan, p *sourcePlan) []*sourcePlan {
	if len(plans) != 0 && plans[len(plans)-1] == p {
		return plans
	}
	return append(plans, p)
}
