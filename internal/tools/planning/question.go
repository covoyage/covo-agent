package planning

import (
	"context"
	"errors"
)

type Question struct {
	Text        string
	Header      string
	Options     []ClarifyOption
	Default     string
	MultiSelect bool
}

type QuestionAnswer struct {
	Text       string
	Selections []string
}

type QuestionFunc func(context.Context, Question) (QuestionAnswer, error)

// QuestionError prevents a failed protocol interaction from becoming a default.
type QuestionError struct{ Err error }

func (e QuestionError) Error() string { return e.Err.Error() }
func (e QuestionError) Unwrap() error { return e.Err }

func QuestionFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var failed QuestionError
	if errors.Is(err, context.Canceled) || errors.As(err, &failed) {
		return err
	}
	return nil
}

func LegacyQuestion(ask AskFunc) QuestionFunc {
	return func(ctx context.Context, question Question) (QuestionAnswer, error) {
		if ask == nil {
			return QuestionAnswer{}, errors.New("no interactive user available")
		}
		var options []string
		for _, option := range question.Options {
			options = append(options, option.Label)
		}
		text := question.Text
		if question.Header != "" {
			text = "[" + question.Header + "] " + text
		}
		answer, err := ask(ctx, text, options, question.Default)
		return QuestionAnswer{Text: answer}, err
	}
}
