package main

import "strings"

type platform struct {
	id, where, sdk string
}

var platforms = []platform{
	{"ios-simulator", "an iOS simulator", "iphonesimulator"},
	{"ios-device", "a physical iPhone", "iphoneos"},
	{"revyl-ios", "a Revyl iOS simulator", "iphonesimulator"},
	{"android", "Android", ""},
}

func platformSDK(id string) string {
	for _, p := range platforms {
		if p.id == id {
			return p.sdk
		}
	}
	return ""
}

func platformList() string {
	parts := make([]string, len(platforms))
	for i, p := range platforms {
		parts[i] = p.where
	}
	return orList(parts)
}

func platformIDs() string {
	parts := make([]string, len(platforms))
	for i, p := range platforms {
		parts[i] = p.id
	}
	return orList(parts)
}

func orList(parts []string) string {
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	default:
		return strings.Join(parts[:len(parts)-1], ", ") + " or " + parts[len(parts)-1]
	}
}
