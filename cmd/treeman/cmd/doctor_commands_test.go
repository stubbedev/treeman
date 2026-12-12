package cmd

import (
	"reflect"
	"testing"
)

func TestDoctorCommandsNameEveryRemediation(t *testing.T) {
	v := reflect.ValueOf(doctorCommands)
	for i := range v.NumField() {
		if v.Field(i).String() == "" {
			t.Errorf("doctor.Commands.%s is empty: a hint would render without its command", v.Type().Field(i).Name)
		}
	}
}
