T='LedgerSurvey|PinLedger'
m() { # name, python edit
  echo "##### $1"; python3 -c "$2" || { echo "EDIT FAILED"; exit 1; }
  go test ./cmd/holdfast ./internal/store -run "$T" 2>&1 | grep -E '^(--- FAIL|ok|FAIL|panic)|_test.go:'
  git checkout -q cmd internal
}
E='
import sys
def ed(p,o,n):
    s=open(p).read(); assert s.count(o)==1,(p,o,s.count(o)); open(p,"w").write(s.replace(o,n))
'
m "survey in front of the listener, as before" "$E
ed('cmd/holdfast/ledgersurvey.go','	go func() {','	func() {')"
m "the view is fixed at the survey's first query, not at the pin" "$E
ed('internal/store/pinned.go','if err := tx.QueryRow(\`SELECT 1 FROM jobs LIMIT 1\`).Scan(&one); err != nil && !errors.Is(err, sql.ErrNoRows) {','_ = errors.Is; _ = one; if false {')"
m "shutdown does not join" "$E
ed('cmd/holdfast/main.go','		survey.wait()','		_ = survey.wait')"
m "shutdown does not cancel the row loop" "$E
ed('internal/store/sqlite.go','		if err := ctx.Err(); err != nil {','		if err := ctx.Err(); false {')"
m "a failed survey is dropped" "$E
ed('cmd/holdfast/ledgersurvey.go','if err != nil && ctx.Err() != nil {','if err != nil {')"
exit 0
