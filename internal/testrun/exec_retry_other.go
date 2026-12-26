//go:build !unix

package testrun

func isETXTBSY(error) bool {
	return false
}
