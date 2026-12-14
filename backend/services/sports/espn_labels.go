package sports

import (
	"strconv"
)

func periodLabel(period int, sport string) string {
	switch sport {
	case "baseball":
		return ordinal(period) + " inning"
	case "basketball":
		return ordinal(period) + " quarter"
	case "football", "australian-football":
		return ordinal(period) + " quarter"
	case "mma", "boxing":
		return "Round " + strconv.Itoa(period)
	case "volleyball":
		return "Set " + strconv.Itoa(period)
	case "lacrosse", "field-hockey", "water-polo":
		return "Period " + strconv.Itoa(period)
	case "hockey":
		return ordinal(period) + " period"
	default:
		return ordinal(period)
	}
}

func ordinal(n int) string {
	s := strconv.Itoa(n)
	if n%100 >= 11 && n%100 <= 13 {
		return s + "th"
	}
	switch n % 10 {
	case 1:
		return s + "st"
	case 2:
		return s + "nd"
	case 3:
		return s + "rd"
	default:
		return s + "th"
	}
}

func soccerShootoutScore(raw *float64) *int {
	if raw == nil || *raw < 0 || *raw > 100 || float64(int(*raw)) != *raw {
		return nil
	}
	value := int(*raw)
	return &value
}
