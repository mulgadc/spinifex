package run

// enterDir marks dir as in use by a run of this process. It is false when a run already uses it.
func (s *Service) enterDir(dir string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.dirs[dir]; busy {
		return false
	}
	if s.dirs == nil {
		s.dirs = map[string]struct{}{}
	}
	s.dirs[dir] = struct{}{}
	return true
}

func (s *Service) leaveDir(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.dirs, dir)
}
