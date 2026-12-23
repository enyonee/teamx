package core

import "testing"

func TestExtractDecisionsNegation(t *testing.T) {
	for _, tc := range []struct {
		msg  string
		want int
	}{
		{"Пока ни о чём не договорились, обсуждение продолжается.", 0},
		{"С коллегой мы не договорились о формате ответа.", 0},
		{"Мы ещё не решили, какой вариант брать дальше.", 0},
		{"Пока не решено, договорились только созвониться завтра.", 0},
		{"Решение: пока не решено, ждём ответа команды.", 0},
		{"We have not agreed to any of these options yet.", 0},
		{"It is not decided whether we decided to keep the cache.", 0},
		{"We haven't agreed to change the storage layer.", 0},
		{"We haven't decided to drop the old endpoint.", 0},
		{"No decision so far, we agreed to nothing concrete.", 0},
		{"Decision: not decided yet, waiting for the team.", 0},

		{"Решили не трогать store.go до релиза.", 1},
		{"Мы договорились не менять формат ответа.", 1},
		{"Решение: не добавлять новые зависимости в проект.", 1},
		{"Договорились: не пушить в main без ревью.", 1},
		{"Decided not to merge the branch before review.", 1},
		{"We agreed to not rename the public API.", 1},
		{"Decision: do not retry failed uploads automatically.", 1},
		{"Decision: show a hint when there is no decision.", 1},
		{"Решили оставить как есть, хотя про сроки не договорились.", 1},
	} {
		if got := extractDecisions(tc.msg); len(got) != tc.want {
			t.Errorf("extractDecisions(%q) = %q, want %d", tc.msg, got, tc.want)
		}
	}
}
