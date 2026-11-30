package linecov

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

// The tests of this package came from a module that checked with testify. These
// helpers keep their calls, with the standard library only: assert reports a
// failure and continues, require stops the test.
var (
	assert  = checker{fatal: false}
	require = checker{fatal: true}
)

type checker struct {
	fatal bool
}

func (c checker) fail(t testing.TB, msgAndArgs []any, format string, args ...any) bool {
	t.Helper()
	msg := fmt.Sprintf(format, args...)
	if len(msgAndArgs) > 0 {
		if f, ok := msgAndArgs[0].(string); ok {
			msg += ": " + fmt.Sprintf(f, msgAndArgs[1:]...)
		} else {
			msg += ": " + fmt.Sprint(msgAndArgs...)
		}
	}
	if c.fatal {
		t.Fatal(msg)
	} else {
		t.Error(msg)
	}
	return false
}

func (c checker) NoError(t testing.TB, err error, msgAndArgs ...any) bool {
	t.Helper()
	if err != nil {
		return c.fail(t, msgAndArgs, "unexpected error: %v", err)
	}
	return true
}

func (c checker) Error(t testing.TB, err error, msgAndArgs ...any) bool {
	t.Helper()
	if err == nil {
		return c.fail(t, msgAndArgs, "expected an error")
	}
	return true
}

func (c checker) ErrorContains(t testing.TB, err error, contains string, msgAndArgs ...any) bool {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), contains) {
		return c.fail(t, msgAndArgs, "error %v does not contain %q", err, contains)
	}
	return true
}

func (c checker) Equal(t testing.TB, expected, actual any, msgAndArgs ...any) bool {
	t.Helper()
	if !objectsAreEqual(expected, actual) {
		return c.fail(t, msgAndArgs, "not equal:\nexpected: %#v\nactual:   %#v", expected, actual)
	}
	return true
}

func (c checker) NotEqual(t testing.TB, expected, actual any, msgAndArgs ...any) bool {
	t.Helper()
	if objectsAreEqual(expected, actual) {
		return c.fail(t, msgAndArgs, "should not be equal: %#v", actual)
	}
	return true
}

func (c checker) True(t testing.TB, value bool, msgAndArgs ...any) bool {
	t.Helper()
	if !value {
		return c.fail(t, msgAndArgs, "should be true")
	}
	return true
}

func (c checker) False(t testing.TB, value bool, msgAndArgs ...any) bool {
	t.Helper()
	if value {
		return c.fail(t, msgAndArgs, "should be false")
	}
	return true
}

func (c checker) Nil(t testing.TB, value any, msgAndArgs ...any) bool {
	t.Helper()
	if !isNil(value) {
		return c.fail(t, msgAndArgs, "expected nil, got %#v", value)
	}
	return true
}

func (c checker) NotNil(t testing.TB, value any, msgAndArgs ...any) bool {
	t.Helper()
	if isNil(value) {
		return c.fail(t, msgAndArgs, "expected a value, got nil")
	}
	return true
}

func (c checker) Zero(t testing.TB, value any, msgAndArgs ...any) bool {
	t.Helper()
	if value != nil && !reflect.ValueOf(value).IsZero() {
		return c.fail(t, msgAndArgs, "expected the zero value, got %#v", value)
	}
	return true
}

func (c checker) Empty(t testing.TB, value any, msgAndArgs ...any) bool {
	t.Helper()
	if !isEmpty(value) {
		return c.fail(t, msgAndArgs, "should be empty, got %#v", value)
	}
	return true
}

func (c checker) NotEmpty(t testing.TB, value any, msgAndArgs ...any) bool {
	t.Helper()
	if isEmpty(value) {
		return c.fail(t, msgAndArgs, "should not be empty")
	}
	return true
}

func (c checker) Len(t testing.TB, value any, length int, msgAndArgs ...any) bool {
	t.Helper()
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Array, reflect.Chan, reflect.Map, reflect.Slice, reflect.String:
		if v.Len() == length {
			return true
		}
		return c.fail(t, msgAndArgs, "should have %d items, has %d: %#v", length, v.Len(), value)
	}
	return c.fail(t, msgAndArgs, "cannot take the length of %#v", value)
}

func (c checker) Contains(t testing.TB, container, element any, msgAndArgs ...any) bool {
	t.Helper()
	found, ok := contains(container, element)
	if !ok {
		return c.fail(t, msgAndArgs, "cannot look for %#v in %#v", element, container)
	}
	if !found {
		return c.fail(t, msgAndArgs, "%#v does not contain %#v", container, element)
	}
	return true
}

func (c checker) NotContains(t testing.TB, container, element any, msgAndArgs ...any) bool {
	t.Helper()
	found, ok := contains(container, element)
	if !ok {
		return c.fail(t, msgAndArgs, "cannot look for %#v in %#v", element, container)
	}
	if found {
		return c.fail(t, msgAndArgs, "%#v should not contain %#v", container, element)
	}
	return true
}

func (c checker) ElementsMatch(t testing.TB, expected, actual any, msgAndArgs ...any) bool {
	t.Helper()
	e, a := reflect.ValueOf(expected), reflect.ValueOf(actual)
	if isEmpty(expected) && isEmpty(actual) {
		return true
	}
	if e.Kind() != reflect.Slice && e.Kind() != reflect.Array || a.Kind() != reflect.Slice && a.Kind() != reflect.Array {
		return c.fail(t, msgAndArgs, "cannot compare the elements of %#v and %#v", expected, actual)
	}
	used := make([]bool, a.Len())
	for i := 0; i < e.Len(); i++ {
		matched := false
		for j := 0; j < a.Len(); j++ {
			if !used[j] && objectsAreEqual(e.Index(i).Interface(), a.Index(j).Interface()) {
				used[j], matched = true, true
				break
			}
		}
		if !matched {
			return c.fail(t, msgAndArgs, "elements differ:\nexpected: %#v\nactual:   %#v", expected, actual)
		}
	}
	for _, u := range used {
		if !u {
			return c.fail(t, msgAndArgs, "elements differ:\nexpected: %#v\nactual:   %#v", expected, actual)
		}
	}
	return true
}

func (c checker) NoFileExists(t testing.TB, path string, msgAndArgs ...any) bool {
	t.Helper()
	info, err := os.Lstat(path)
	if err == nil && !info.IsDir() {
		return c.fail(t, msgAndArgs, "file %q exists", path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return c.fail(t, msgAndArgs, "checking %q: %v", path, err)
	}
	return true
}

func (c checker) Greater(t testing.TB, a, b any, msgAndArgs ...any) bool {
	t.Helper()
	if order(a, b) <= 0 {
		return c.fail(t, msgAndArgs, "%v is not greater than %v", a, b)
	}
	return true
}

func (c checker) GreaterOrEqual(t testing.TB, a, b any, msgAndArgs ...any) bool {
	t.Helper()
	if order(a, b) < 0 {
		return c.fail(t, msgAndArgs, "%v is not greater than or equal to %v", a, b)
	}
	return true
}

func (c checker) Less(t testing.TB, a, b any, msgAndArgs ...any) bool {
	t.Helper()
	if order(a, b) >= 0 {
		return c.fail(t, msgAndArgs, "%v is not less than %v", a, b)
	}
	return true
}

// order compares two numbers of the same kind.
func order(a, b any) int {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	switch {
	case va.CanInt() && vb.CanInt():
		return cmp.Compare(va.Int(), vb.Int())
	case va.CanUint() && vb.CanUint():
		return cmp.Compare(va.Uint(), vb.Uint())
	case va.CanFloat() && vb.CanFloat():
		return cmp.Compare(va.Float(), vb.Float())
	}
	panic(fmt.Sprintf("cannot order %T and %T", a, b))
}

func objectsAreEqual(expected, actual any) bool {
	if expected == nil || actual == nil {
		return expected == actual
	}
	if e, ok := expected.([]byte); ok {
		a, ok := actual.([]byte)
		return ok && string(e) == string(a)
	}
	return reflect.DeepEqual(expected, actual)
}

func isNil(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return v.IsNil()
	}
	return false
}

func isEmpty(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Array, reflect.Chan, reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Pointer:
		if v.IsNil() {
			return true
		}
		return isEmpty(v.Elem().Interface())
	}
	return v.IsZero()
}

// contains reports whether container holds element: a substring of a string,
// a key of a map, or an element of a slice or array.
func contains(container, element any) (found, ok bool) {
	v := reflect.ValueOf(container)
	switch v.Kind() {
	case reflect.String:
		s, ok := element.(string)
		if !ok {
			return false, false
		}
		return strings.Contains(v.String(), s), true
	case reflect.Map:
		for _, key := range v.MapKeys() {
			if objectsAreEqual(key.Interface(), element) {
				return true, true
			}
		}
		return false, true
	case reflect.Array, reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			if objectsAreEqual(v.Index(i).Interface(), element) {
				return true, true
			}
		}
		return false, true
	}
	return false, false
}
