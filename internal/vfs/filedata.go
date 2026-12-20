package vfs

import "math/bits"

// pageSize is the unit file contents are stored and copied in: PostgreSQL's
// block and WAL page size, so a write to a relation or a WAL segment copies
// only the pages it touches.
const pageSize = 8192

// fileData is a regular file's contents, in pages. After Clone both trees
// hold the same pages; a write copies only the page it changes (copy on
// write per page), so a fork that appends to a 16 MB WAL segment copies a
// few pages, not the segment.
type fileData struct {
	size int64
	// pages[i] holds bytes [i*pageSize, (i+1)*pageSize). An owned page is
	// pageSize long; a shared one may be shorter (the exact-size tail set
	// keeps), and the bytes it lacks read as zeros, as a nil page does.
	pages [][]byte
	// owned has bit i set when pages[i] belongs to this file alone and may
	// be written in place. nil: no page is owned (all shared or nil).
	owned []uint64
}

func (d *fileData) isOwned(i int) bool {
	w := i / 64
	return w < len(d.owned) && d.owned[w]&(1<<(uint(i)%64)) != 0
}

func (d *fileData) setOwned(i int) {
	w := i / 64
	if w >= len(d.owned) {
		d.owned = append(d.owned, make([]uint64, w+1-len(d.owned))...)
	}
	d.owned[w] |= 1 << (uint(i) % 64)
}

// share gives up ownership of every page: another tree now holds them.
// It writes nothing when no page is owned, so a snapshot that many forks
// clone stays read-only.
func (d *fileData) share() {
	if d.owned != nil {
		d.owned = nil
	}
}

// clone is a copy that shares every page with d.
func (d *fileData) clone() fileData {
	c := fileData{size: d.size}
	if len(d.pages) > 0 {
		c.pages = make([][]byte, len(d.pages))
		copy(c.pages, d.pages)
	}
	return c
}

// page returns page i for writing: owned, allocated and pageSize long.
func (d *fileData) page(i int) []byte {
	p := d.pages[i]
	if d.isOwned(i) {
		return p
	}
	np := make([]byte, pageSize)
	if p != nil {
		copy(np, p)
	}
	d.pages[i] = np
	d.setOwned(i)
	return np
}

// readAt copies the bytes from pos into buf and returns how many it copied.
func (d *fileData) readAt(buf []byte, pos int64) int {
	if pos >= d.size {
		return 0
	}
	if rest := d.size - pos; int64(len(buf)) > rest {
		buf = buf[:rest]
	}
	n := 0
	for n < len(buf) {
		i, off := int(pos/pageSize), int(pos%pageSize)
		c := min(len(buf)-n, pageSize-off)
		p := d.pages[i]
		copied := 0
		if off < len(p) {
			copied = copy(buf[n:n+c], p[off:])
		}
		clear(buf[n+copied : n+c])
		n += c
		pos += int64(c)
	}
	return n
}

// writeAt writes buf at pos, growing the file as needed; bytes between the
// old end and pos read as zeros.
func (d *fileData) writeAt(buf []byte, pos int64) {
	end := pos + int64(len(buf))
	if end > d.size {
		d.grow(end)
	}
	for len(buf) > 0 {
		i, off := int(pos/pageSize), int(pos%pageSize)
		c := copy(d.page(i)[off:], buf)
		buf = buf[c:]
		pos += int64(c)
	}
}

// grow extends the file to size with zeros.
func (d *fileData) grow(size int64) {
	n := int((size + pageSize - 1) / pageSize)
	if n > len(d.pages) {
		if n > cap(d.pages) {
			np := make([][]byte, len(d.pages), max(n, 2*cap(d.pages)))
			copy(np, d.pages)
			d.pages = np
		}
		d.pages = d.pages[:n]
	}
	d.size = size
}

// truncate sets the size. Shrinking drops the pages past the end and zeros
// the tail of the last one, so growing again reads zeros there.
func (d *fileData) truncate(size int64) {
	if size >= d.size {
		d.grow(size)
		return
	}
	n := int((size + pageSize - 1) / pageSize)
	clear(d.pages[n:])
	d.pages = d.pages[:n]
	for w := n / 64; w < len(d.owned); w++ {
		if w == n/64 {
			d.owned[w] &= 1<<(uint(n)%64) - 1
		} else {
			d.owned[w] = 0
		}
	}
	if off := int(size % pageSize); off != 0 && d.pages[n-1] != nil {
		clear(d.page(n - 1)[off:])
	}
	d.size = size
}

// reset empties the file.
func (d *fileData) reset() { *d = fileData{} }

// set makes data the file's contents, taking ownership of it, in place: a
// small file costs its size, not a page. A partial last page stays unowned,
// so a write copies it into a full page first.
func (d *fileData) set(data []byte) {
	d.reset()
	if len(data) == 0 {
		return
	}
	n := (len(data) + pageSize - 1) / pageSize
	d.pages = make([][]byte, n)
	d.owned = make([]uint64, (n+63)/64)
	for i := range n {
		lo := i * pageSize
		hi := min(lo+pageSize, len(data))
		d.pages[i] = data[lo:hi:hi]
	}
	full := len(data) / pageSize
	for i := range full {
		d.owned[i/64] |= 1 << (uint(i) % 64)
	}
	d.size = int64(len(data))
}

// bytes returns a copy of the contents.
func (d *fileData) bytes() []byte {
	b := make([]byte, d.size)
	d.readAt(b, 0)
	return b
}

// ownedPages counts the pages this file holds alone (tests).
func (d *fileData) ownedPages() int {
	n := 0
	for _, w := range d.owned {
		n += bits.OnesCount64(w)
	}
	return n
}
