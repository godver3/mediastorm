package debrid

import (
	"fmt"
)

func skipBencodedValue(data []byte, position, depth int) (int, error) {
	if depth > 128 {
		return position, fmt.Errorf("bencode nesting exceeds limit")
	}
	if position >= len(data) {
		return position, fmt.Errorf("unexpected end of input")
	}
	switch data[position] {
	case 'i':
		end := position + 1
		for end < len(data) && data[end] != 'e' {
			end++
		}
		if end >= len(data) {
			return position, fmt.Errorf("unterminated integer")
		}
		return end + 1, nil
	case 'l':
		position++
		for position < len(data) && data[position] != 'e' {
			next, err := skipBencodedValue(data, position, depth+1)
			if err != nil {
				return position, err
			}
			position = next
		}
		if position >= len(data) {
			return position, fmt.Errorf("unterminated list")
		}
		return position + 1, nil
	case 'd':
		position++
		for position < len(data) && data[position] != 'e' {
			_, next, err := readBencodedString(data, position)
			if err != nil {
				return position, err
			}
			position = next
			position, err = skipBencodedValue(data, position, depth+1)
			if err != nil {
				return position, err
			}
		}
		if position >= len(data) {
			return position, fmt.Errorf("unterminated dictionary")
		}
		return position + 1, nil
	default:
		if data[position] >= '0' && data[position] <= '9' {
			_, next, err := readBencodedString(data, position)
			return next, err
		}
		return position, fmt.Errorf("unexpected token %q", data[position])
	}
}
