package usstocks

import "testing"

func TestShortName(t *testing.T) {
	for in, want := range map[string]string{
		"Alcoa Corporation Common Stock":                             "Alcoa Corporation",
		"Alphabet Inc. Class A Common Stock":                         "Alphabet Inc.",
		"Ares Acquisition Corporation III Class A Ordinary Shares":   "Ares Acquisition Corporation III",
		"Novartis AG American Depositary Shares each representing 1": "Novartis AG",
		"The Cooper Companies":                                       "The Cooper Companies",
	} {
		if got := ShortName(in); got != want {
			t.Errorf("ShortName(%q) = %q, want %q", in, got, want)
		}
	}
}
