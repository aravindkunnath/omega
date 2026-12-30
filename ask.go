package main

// Questions a plugin puts to you, with choices to pick from.

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
)

type Question struct {
	Text     string   `json:"question"`
	Options  []string `json:"options"`
	Multiple bool     `json:"multiple"` // any number may be picked
}

// ask answers a plugin's "user/ask".
func (a *Agent) ask(ctx context.Context, q Question) (string, error) {
	if a.parent != nil || a.Question == nil {
		return "", errors.New("there is nobody to ask; go by your own judgment and say what you assumed")
	}
	if q.Text == "" {
		return "", errors.New("there is no question")
	}
	q.Text = clean(q.Text)
	q.Options = slices.Clone(q.Options)
	for i := range q.Options {
		q.Options[i] = strings.Join(strings.Fields(clean(q.Options[i])), " ")
	}
	a.askMu.Lock()
	defer a.askMu.Unlock()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	answer, ok := a.Question(q)
	if !ok {
		return "", errors.New("the user did not answer")
	}
	return answer, nil
}

// picked turns "2" or "1,3" into the options they number; other text is the
// answer as typed.
func picked(q Question, typed string) string {
	var out []string
	for _, f := range strings.FieldsFunc(typed, func(r rune) bool { return r == ',' || r == ' ' }) {
		n, err := strconv.Atoi(f)
		if err != nil || n < 1 || n > len(q.Options) {
			return typed
		}
		out = append(out, q.Options[n-1])
	}
	if len(out) == 0 || len(out) > 1 && !q.Multiple {
		return typed
	}
	return strings.Join(out, ", ")
}
