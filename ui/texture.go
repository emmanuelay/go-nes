package ui

import (
	"image"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/go-gl/gl/v2.1/gl"
)

const textureSize = 4096
const textureDim = textureSize / 256
const textureCount = textureDim * textureDim

type Texture struct {
	texture uint32
	lookup  map[string]int
	reverse [textureCount]string
	access  [textureCount]int
	counter int
	ch      chan string
}

func NewTexture() *Texture {
	texture := createTexture()
	gl.BindTexture(gl.TEXTURE_2D, texture)
	gl.TexImage2D(
		gl.TEXTURE_2D, 0, gl.RGBA,
		textureSize, textureSize,
		0, gl.RGBA, gl.UNSIGNED_BYTE, nil)
	gl.BindTexture(gl.TEXTURE_2D, 0)
	t := Texture{}
	t.texture = texture
	t.lookup = make(map[string]int)
	t.ch = make(chan string, 1024)
	return &t
}

func (t *Texture) Purge() {
	for {
		select {
		case path := <-t.ch:
			delete(t.lookup, path)
		default:
			return
		}
	}
}

func (t *Texture) Bind() {
	gl.BindTexture(gl.TEXTURE_2D, t.texture)
}

func (t *Texture) Unbind() {
	gl.BindTexture(gl.TEXTURE_2D, 0)
}

func (t *Texture) Lookup(path string) (x, y, dx, dy float32) {
	if index, ok := t.lookup[path]; ok {
		return t.coord(index)
	} else {
		return t.coord(t.load(path))
	}
}

func (t *Texture) mark(index int) {
	t.counter++
	t.access[index] = t.counter
}

func (t *Texture) lru() int {
	minIndex := 0
	minValue := t.counter + 1
	for i, n := range t.access {
		if n < minValue {
			minIndex = i
			minValue = n
		}
	}
	return minIndex
}

func (t *Texture) coord(index int) (x, y, dx, dy float32) {
	x = float32(index%textureDim) / textureDim
	y = float32(index/textureDim) / textureDim
	dx = 1.0 / textureDim
	dy = dx * 240 / 256
	return
}

func (t *Texture) load(path string) int {
	index := t.lru()
	delete(t.lookup, t.reverse[index])
	t.mark(index)
	t.lookup[path] = index
	t.reverse[index] = path
	x := int32((index % textureDim) * 256)
	y := int32((index / textureDim) * 256)
	im := copyImage(t.loadThumbnail(path))
	size := im.Rect.Size()
	gl.TexSubImage2D(
		gl.TEXTURE_2D, 0, x, y, int32(size.X), int32(size.Y),
		gl.RGBA, gl.UNSIGNED_BYTE, gl.Ptr(im.Pix))
	return index
}

func (t *Texture) loadThumbnail(romPath string) image.Image {
	_, name := path.Split(romPath)
	name = strings.TrimSuffix(name, ".nes")
	name = strings.Replace(name, "_", " ", -1)
	name = strings.Title(name)
	im := CreateGenericThumbnail(name)
	hash, err := hashFile(romPath)
	if err != nil {
		return im
	}
	filename := thumbnailPath(hash)
	if _, err := os.Stat(filename); os.IsNotExist(err) {
		go t.downloadThumbnail(romPath, hash)
		return im
	} else {
		thumbnail, err := loadPNG(filename)
		if err != nil {
			return im
		}
		return thumbnail
	}
}

// thumbnailClient gives up on a server that stops answering, so that a
// download's goroutine always ends.
var thumbnailClient = &http.Client{Timeout: 30 * time.Second}

func (t *Texture) downloadThumbnail(romPath, hash string) error {
	if err := fetchThumbnail(thumbnailURL(hash), thumbnailPath(hash)); err != nil {
		return err
	}

	t.ch <- romPath

	return nil
}

// fetchThumbnail downloads url to filename. The file is written under
// another name and renamed when complete: the main loop (and the macOS
// app) takes whatever is at filename for the thumbnail, and would never
// replace a part of one left there by a download that failed.
func fetchThumbnail(url, filename string) error {
	dir, _ := path.Split(filename)

	resp, err := thumbnailClient.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	file, err := os.CreateTemp(dir, "download-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name()) // unless renamed

	_, err = io.Copy(file, resp.Body)
	if err == nil {
		err = file.Chmod(0644)
	}
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), filename)
}
