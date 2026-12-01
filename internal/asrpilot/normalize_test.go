package asrpilot

import "testing"

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"Dorian's  well-known—portrait.": "dorians well known portrait",
		"  Mr. Hyde!  ":                  "mr hyde",
		"":                               "",
		"ÉLAN":                           "élan",
		"In 1984 he paid 3.5 pounds.":    "in nineteen eighty four he paid three point five pounds",
		"1,000 men on the 21st":          "one thousand men on the twenty first",
		"Mister Smith met Dr. Who":       "mr smith met dr who",
		"Mrs Hudson, Saint Paul's":       "mrs hudson st pauls",
		"1900 1905 2005 2024 240":        "nineteen hundred nineteen oh five two thousand five twenty twenty four two hundred forty",
		"the 3rd, 12th and 40th":         "the third twelfth and fortieth",
		"version 3.":                     "version three",
	} {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}
