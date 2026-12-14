package lx

import (
	"bytes"
	"compress/zlib"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"strings"

	"github.com/dop251/goja"
)

// maxScriptBody bounds one answer from an address a script asked for.
const maxScriptBody = 10 << 20

const scriptUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

func userAgentOf() string { return scriptUserAgent }

func readAll(r io.Reader, max int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, max))
}

// newJSUtils is the `lx.utils` a script finds: the encodings and ciphers the sources in the
// wild actually use — buffer, crypto (md5 / aes / rsa / randomBytes) and zlib.
func newJSUtils(vm *goja.Runtime) map[string]any {
	return map[string]any{
		"buffer": map[string]any{
			"from":        bufferFrom,
			"bufToString": bufToString,
			"concat":      bufferConcat,
		},
		"crypto": map[string]any{
			"md5":         md5Hex,
			"randomBytes": func(n int) ([]byte, error) { return randomBytes(n) },
			"aesEncrypt":  aesCrypt(vm, true),
			"aesDecrypt":  aesCrypt(vm, false),
			"rsaEncrypt":  rsaEncrypt(vm),
		},
		"zlib": map[string]any{
			"inflate": zlibInflate(vm),
			"deflate": zlibDeflate(vm),
		},
	}
}

func normalizeEncoding(e string) string {
	switch strings.ToLower(strings.TrimSpace(e)) {
	case "hex":
		return "hex"
	case "base64":
		return "base64"
	case "binary", "latin1":
		return "binary"
	default:
		return "utf-8"
	}
}

// bufferFrom is `utils.buffer.from(str, encoding)`.
func bufferFrom(str string, encoding string) ([]byte, error) {
	switch normalizeEncoding(encoding) {
	case "hex":
		return hex.DecodeString(strings.TrimSpace(str))
	case "base64":
		return base64.StdEncoding.DecodeString(strings.TrimSpace(str))
	default:
		return []byte(str), nil
	}
}

// bufToString is `utils.buffer.bufToString(buf, encoding)`.
func bufToString(buf []byte, encoding string) string {
	switch normalizeEncoding(encoding) {
	case "hex":
		return hex.EncodeToString(buf)
	case "base64":
		return base64.StdEncoding.EncodeToString(buf)
	default:
		return string(buf)
	}
}

// bufferConcat joins what a script handed over, each piece read the same way.
func bufferConcat(vm *goja.Runtime, parts ...goja.Value) ([]byte, error) {
	var out []byte
	for _, p := range parts {
		b, err := bytesOf(vm, p)
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	return out, nil
}

func md5Hex(str string) string {
	sum := md5.Sum([]byte(str))
	return hex.EncodeToString(sum[:])
}

func randomBytes(n int) ([]byte, error) {
	if n < 0 || n > 1<<20 {
		return nil, fmt.Errorf("randomBytes 要的字节数不对：%d", n)
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, nil
}

// aesCrypt is `utils.crypto.aesEncrypt` / `aesDecrypt`. Every argument may be a string or a
// buffer, and the mode names the grouping (…-ecb / …-cbc) with PKCS#7 padding, as Node's
// crypto does by default.
func aesCrypt(vm *goja.Runtime, encrypt bool) func(goja.Value, goja.Value, goja.Value, goja.Value) ([]byte, error) {
	return func(dataV, modeV, keyV, ivV goja.Value) ([]byte, error) {
		data, err := bytesOf(vm, dataV)
		if err != nil {
			return nil, err
		}
		key, err := bytesOf(vm, keyV)
		if err != nil {
			return nil, err
		}
		iv, err := bytesOf(vm, ivV)
		if err != nil {
			return nil, err
		}
		mode := strings.ToLower(strings.TrimSpace(modeV.String()))

		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, fmt.Errorf("aes 密钥不对（%d 字节）：%w", len(key), err)
		}
		bs := block.BlockSize()
		switch {
		case strings.Contains(mode, "ecb"):
			if encrypt {
				plain := pkcs7Pad(data, bs)
				out := make([]byte, len(plain))
				for i := 0; i < len(plain); i += bs {
					block.Encrypt(out[i:i+bs], plain[i:i+bs])
				}
				return out, nil
			}
			if len(data)%bs != 0 {
				return nil, fmt.Errorf("aes-ecb 密文不是分组长度的整数倍")
			}
			out := make([]byte, len(data))
			for i := 0; i < len(data); i += bs {
				block.Decrypt(out[i:i+bs], data[i:i+bs])
			}
			return pkcs7Unpad(out)
		case strings.Contains(mode, "cbc"):
			iv = padOrTrim(iv, bs)
			if encrypt {
				plain := pkcs7Pad(data, bs)
				out := make([]byte, len(plain))
				cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, plain)
				return out, nil
			}
			if len(data)%bs != 0 {
				return nil, fmt.Errorf("aes-cbc 密文不是分组长度的整数倍")
			}
			out := make([]byte, len(data))
			cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, data)
			return pkcs7Unpad(out)
		default:
			return nil, fmt.Errorf("不认识的 aes 模式：%s", mode)
		}
	}
}

// rsaEncrypt is `utils.crypto.rsaEncrypt(buffer, publicKey)`: PKCS#1 v1.5 with the PEM or bare
// base64 key a script carries.
func rsaEncrypt(vm *goja.Runtime) func(goja.Value, goja.Value) ([]byte, error) {
	return func(dataV, keyV goja.Value) ([]byte, error) {
		data, err := bytesOf(vm, dataV)
		if err != nil {
			return nil, err
		}
		raw, err := bytesOf(vm, keyV)
		if err != nil {
			return nil, err
		}
		pub, err := parsePublicKey(string(raw))
		if err != nil {
			return nil, err
		}
		return rsa.EncryptPKCS1v15(rand.Reader, pub, data)
	}
}

func parsePublicKey(s string) (*rsa.PublicKey, error) {
	s = strings.TrimSpace(s)
	if block, _ := pem.Decode([]byte(s)); block != nil {
		s = strings.TrimSpace(string(block.Bytes))
	} else if decoded, err := base64.StdEncoding.DecodeString(s); err == nil && len(decoded) > 0 {
		// A DER key pasted without its PEM wrapper.
		if k, err := x509.ParsePKIXPublicKey(decoded); err == nil {
			if rk, ok := k.(*rsa.PublicKey); ok {
				return rk, nil
			}
		}
	}
	if k, err := x509.ParsePKIXPublicKey([]byte(s)); err == nil {
		if rk, ok := k.(*rsa.PublicKey); ok {
			return rk, nil
		}
	}
	return nil, fmt.Errorf("rsa 公钥读不出来")
}

func zlibInflate(vm *goja.Runtime) func(goja.Value) ([]byte, error) {
	return func(v goja.Value) ([]byte, error) {
		b, err := bytesOf(vm, v)
		if err != nil {
			return nil, err
		}
		r, err := zlib.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		defer r.Close()
		return io.ReadAll(io.LimitReader(r, maxScriptBody))
	}
}

func zlibDeflate(vm *goja.Runtime) func(goja.Value) ([]byte, error) {
	return func(v goja.Value) ([]byte, error) {
		b, err := bytesOf(vm, v)
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		w := zlib.NewWriter(&buf)
		if _, err := w.Write(b); err != nil {
			return nil, err
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
}

// bytesOf reads a string, a Buffer, an ArrayBuffer or a typed array the way a script handed it.
func bytesOf(vm *goja.Runtime, v goja.Value) ([]byte, error) {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil, nil
	}
	switch x := v.Export().(type) {
	case string:
		return []byte(x), nil
	case []byte:
		return x, nil
	case goja.ArrayBuffer:
		return x.Bytes(), nil
	}
	obj := v.ToObject(vm)
	if obj == nil {
		return nil, fmt.Errorf("读不出字节")
	}
	n := obj.Get("byteLength")
	if n == nil || goja.IsUndefined(n) {
		n = obj.Get("length")
	}
	if n == nil || goja.IsUndefined(n) {
		return nil, fmt.Errorf("读不出字节")
	}
	size := int(n.ToInteger())
	if size < 0 || size > maxScriptBody {
		return nil, fmt.Errorf("字节数不对：%d", size)
	}
	out := make([]byte, size)
	for i := 0; i < size; i++ {
		elem := obj.Get(fmt.Sprint(i))
		if elem == nil {
			return nil, fmt.Errorf("读不出第 %d 个字节", i)
		}
		out[i] = byte(elem.ToInteger())
	}
	return out, nil
}

func padOrTrim(b []byte, size int) []byte {
	if len(b) >= size {
		return b[:size]
	}
	out := make([]byte, size)
	copy(out, b)
	return out
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	pad := blockSize - len(data)%blockSize
	return append(bytes.Clone(data), bytes.Repeat([]byte{byte(pad)}, pad)...)
}

func pkcs7Unpad(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return data, nil
	}
	pad := int(data[len(data)-1])
	if pad <= 0 || pad > len(data) {
		return nil, fmt.Errorf("pkcs7 填充不对")
	}
	return data[:len(data)-pad], nil
}
