package a

type failure = error

func missing[T any](items []T, problem failure) bool {
	if problem != nil || len(items) == 0 { // want "handle problem in its own branch first"
		return true
	}
	return false
}

func skip(err error, empty bool) {
	for {
		if empty || nil != err { // want "handle err in its own branch first"
			continue
		}
		break
	}
}

func keep(err error, empty bool) error {
	if err != nil || empty {
		return err
	}
	if err != nil && empty {
		return nil
	}
	var ptr *int
	if ptr != nil || empty {
		return nil
	}
	return nil
}

func named(empty bool) (err error) {
	if err != nil || empty {
		return
	}
	return nil
}

func shadow(err error, empty bool) {
	if err != nil || empty { // want "handle err in its own branch first"
		if err := "other"; err == "" {
			print(err)
		}
		return
	}
}
