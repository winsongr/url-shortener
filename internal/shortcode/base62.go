package shortcode

const (
	alphabet   = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	base       = int64(len(alphabet))
	codeLength = 7
)

func Encode(id int64) string {
	buf := make([]byte, codeLength)
	for i := codeLength - 1; i >= 0; i-- {
		buf[i] = alphabet[id%base]
		id /= base
	}
	return string(buf)
}
