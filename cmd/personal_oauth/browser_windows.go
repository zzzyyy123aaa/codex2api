package main

import "golang.org/x/sys/windows"

func openBrowser(uri string) error {
	u, err := windows.UTF16PtrFromString(uri)
	if err != nil {
		return errLogin
	}
	return windows.ShellExecute(0, nil, u, nil, nil, windows.SW_SHOWNORMAL)
}
