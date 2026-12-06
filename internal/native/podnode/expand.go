package podnode

import "strings"

// expand resolves Kubernetes $(VAR) references. It follows the kubelet's
// rules: $$(VAR) is the escape for a literal $(VAR), and a reference to a
// variable that is not defined is left untouched.
func expand(input string, lookup func(string) (string, bool)) string {
	if !strings.Contains(input, "$") {
		return input
	}
	var output strings.Builder
	for index := 0; index < len(input); index++ {
		if input[index] != '$' || index+1 >= len(input) {
			output.WriteByte(input[index])
			continue
		}
		switch input[index+1] {
		case '$':
			output.WriteByte('$')
			index++
		case '(':
			end := strings.IndexByte(input[index+2:], ')')
			if end < 0 {
				output.WriteByte('$')
				continue
			}
			name := input[index+2 : index+2+end]
			if value, ok := lookup(name); ok {
				output.WriteString(value)
			} else {
				output.WriteString("$(" + name + ")")
			}
			index += end + 2
		default:
			output.WriteByte('$')
		}
	}
	return output.String()
}

func expandAll(values []string, lookup func(string) (string, bool)) []string {
	expanded := make([]string, len(values))
	for index, value := range values {
		expanded[index] = expand(value, lookup)
	}
	return expanded
}
