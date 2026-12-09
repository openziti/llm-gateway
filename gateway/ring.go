package gateway

// ring is a fixed-capacity buffer that keeps the most recent items, dropping
// the oldest when full. it is not safe for concurrent use; its owner locks.
type ring[T any] struct {
	items []T
	start int // index of the oldest item
	n     int
}

func newRing[T any](capacity int) ring[T] {
	return ring[T]{items: make([]T, capacity)}
}

func (r *ring[T]) push(v T) {
	if r.n < len(r.items) {
		r.items[(r.start+r.n)%len(r.items)] = v
		r.n++
		return
	}
	r.items[r.start] = v
	r.start = (r.start + 1) % len(r.items)
}

func (r *ring[T]) len() int {
	return r.n
}

// at returns the i'th item held, oldest first.
func (r *ring[T]) at(i int) T {
	return r.items[(r.start+i)%len(r.items)]
}

// all returns every item held, oldest first.
func (r *ring[T]) all() []T {
	out := make([]T, r.n)
	for i := range r.n {
		out[i] = r.at(i)
	}
	return out
}
