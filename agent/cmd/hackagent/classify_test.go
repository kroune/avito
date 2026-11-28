package main

import (
	"testing"

	"hackagent/internal/model"
)

func TestAnswerModeFromResponseDefaultsToMulti(t *testing.T) {
	tests := []struct {
		name     string
		response string
		want     model.AnswerMode
	}{
		{name: "unique", response: "unique\nnone", want: model.AnswerUnique},
		{name: "multi", response: "multi\nany order is accepted", want: model.AnswerMulti},
		{name: "empty", response: "", want: model.AnswerMulti},
		{name: "malformed", response: "I cannot determine this", want: model.AnswerMulti},
		{name: "almost unique", response: "unique-looking but uncertain", want: model.AnswerMulti},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := answerModeFromResponse(tt.response); got != tt.want {
				t.Fatalf("answerModeFromResponse(%q) = %q, want %q", tt.response, got, tt.want)
			}
		})
	}
}
