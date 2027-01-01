package assurance

import "binlog_server/internal/binlog"

func (p *pass) readLocalDir(dir string) (map[string]bool, error) {
	present := map[string]bool{}
	if p.opt.SkipLocal {
		return present, nil
	}
	entries, err := binlog.ReadDir(dir)
	if err != nil {
		p.rep.LocalErr = err
		return present, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			present[e.Name()] = true
		}
	}
	return present, nil
}

func (p *pass) skippedLocalCheck(row VerifyRow) Check {
	if uploaded(row) {
		return Check{Method: MethodAbsent, Reason: "object-only pass on non-local cluster node"}
	}
	return Check{Method: MethodSkipped, Reason: "object-only pass on non-local cluster node"}
}

func localOnlyFinding(kind string) bool {
	switch kind {
	case KindVerifyFailed, KindLocalMissing, KindLocalUnreadable:
		return true
	default:
		return false
	}
}
