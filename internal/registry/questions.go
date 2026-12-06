package registry

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/ddombrow/malachi/agent"

	"github.com/ddombrow/malachi-legion/internal/config"
)

// Question types, as the agents screen and the database name them.
const (
	QuestionChoice = "choice"
	QuestionScore  = "score"
	QuestionYesNo  = "yesno"
)

// DefaultQuestions are the classifier's questions until the agents screen
// changes them: the ones malachi's decision tests ask, which legion can
// later route on (a trivial order needs no strong model).
var DefaultQuestions = []config.Question{
	{
		Name: "kind", Type: QuestionChoice,
		Instructions: "What kind of change does this work order ask for?",
		Options: []config.Option{
			{Name: "feature", Meaning: "new behaviour the software does not have yet"},
			{Name: "bugfix", Meaning: "behaviour that exists but is wrong"},
			{Name: "refactor", Meaning: "a change to the code's structure that keeps its behaviour"},
			{Name: "docs", Meaning: "documentation, comments or text only"},
		},
	},
	{
		Name: "size", Type: QuestionScore,
		Instructions: "How much work is this for an engineer who knows the codebase?",
		Levels:       []string{"trivial: a line or two", "small: one file, under an hour", "medium: a few files, a day", "large: many files or a design change"},
	},
	{
		Name: "ui", Type: QuestionYesNo,
		Instructions: "Does the work change what a user sees or does in a user interface?",
		Yes:          "it changes a screen, page, layout or interaction",
		No:           "it is behind the scenes: logic, data, tooling or docs",
	},
}

var questionName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// ValidateQuestions checks a classifier's questions.
func ValidateQuestions(qs []config.Question) error {
	if len(qs) == 0 {
		return errors.New("a classifier needs at least one question")
	}
	seen := map[string]bool{}
	for i, q := range qs {
		label := fmt.Sprintf("question %d", i+1)
		if !questionName.MatchString(q.Name) {
			return fmt.Errorf("%s: name %q: lower-case letters, digits and _, starting with a letter", label, q.Name)
		}
		label = fmt.Sprintf("question %q", q.Name)
		if seen[q.Name] {
			return fmt.Errorf("%s is named twice", label)
		}
		seen[q.Name] = true
		if q.Instructions == "" {
			return fmt.Errorf("%s needs instructions: what should the model judge?", label)
		}
		switch q.Type {
		case QuestionChoice:
			if len(q.Options) < 2 {
				return fmt.Errorf("%s needs at least two options", label)
			}
			names := map[string]bool{}
			for _, o := range q.Options {
				if o.Name == "" || names[o.Name] {
					return fmt.Errorf("%s: option names must be given and different", label)
				}
				names[o.Name] = true
			}
		case QuestionScore:
			if len(q.Levels) < 2 {
				return fmt.Errorf("%s needs at least two levels", label)
			}
		case QuestionYesNo:
		default:
			return fmt.Errorf("%s: type %q: want choice, score or yesno", label, q.Type)
		}
	}
	return nil
}

// DecideQuestions turns qs into malachi's request form.
func DecideQuestions(qs []config.Question) map[string]agent.Question {
	out := map[string]agent.Question{}
	for _, q := range qs {
		aq := agent.Question{Instructions: q.Instructions}
		switch q.Type {
		case QuestionChoice:
			aq.Type = agent.QuestionChoice
			aq.Options = map[string]string{}
			for _, o := range q.Options {
				aq.Options[o.Name] = o.Meaning
			}
		case QuestionScore:
			aq.Type, aq.Levels = agent.QuestionScore, q.Levels
		case QuestionYesNo:
			aq.Type, aq.Yes, aq.No = agent.QuestionYesNo, q.Yes, q.No
		}
		out[q.Name] = aq
	}
	return out
}
