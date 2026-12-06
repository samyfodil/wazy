package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"time"

	"github.com/samyfodil/wazy/api"
)

// The kernel runs on the part of WASI preview 1 it imports: its command line, clocks, randomness,
// the console on stdin and stdout, its log on stderr, and its initrd as the file /initrd.

const (
	errnoSuccess = 0
	errnoAgain   = 6
	errnoBadf    = 8
	errnoInval   = 28
	errnoNoent   = 44
	errnoNotdir  = 54
	errnoRofs    = 69

	// preopen is the file descriptor of the directory holding the initrd.
	preopen = 3
)

type file struct {
	data []byte
	pos  int
}

func (k *kernel) u32(p uint32) uint32 {
	v, _ := k.mem.ReadUint32Le(p)
	return v
}

func (k *kernel) u64(p uint32) uint64 {
	v, _ := k.mem.ReadUint64Le(p)
	return v
}

func (k *kernel) bytes(p, n uint32) []byte {
	b, ok := k.mem.Read(p, n)
	if !ok {
		panic(fmt.Errorf("guest memory %#x+%d is out of range", p, n))
	}
	return b
}

func (k *kernel) clockNs(id uint32) uint64 {
	if id == 0 {
		return uint64(time.Now().UnixNano())
	}
	return uint64(time.Since(k.start))
}

func (k *kernel) queued() int {
	k.inMu.Lock()
	defer k.inMu.Unlock()
	return len(k.input)
}

func (k *kernel) wasiImports() map[string]api.GoModuleFunc {
	return map[string]api.GoModuleFunc{
		"args_sizes_get": func(_ context.Context, _ api.Module, s []uint64) {
			n := 0
			for _, a := range k.args {
				n += len(a)
			}
			k.mem.WriteUint32Le(uint32(s[0]), uint32(len(k.args)))
			k.mem.WriteUint32Le(uint32(s[1]), uint32(n))
			s[0] = errnoSuccess
		},
		"args_get": func(_ context.Context, _ api.Module, s []uint64) {
			argv, buf := uint32(s[0]), uint32(s[1])
			for i, a := range k.args {
				k.mem.WriteUint32Le(argv+4*uint32(i), buf)
				k.mem.Write(buf, a)
				buf += uint32(len(a))
			}
			s[0] = errnoSuccess
		},
		"clock_time_get": func(_ context.Context, _ api.Module, s []uint64) {
			k.flushIRQ()
			id := uint32(s[0])
			if id > 3 {
				s[0] = errnoInval
				return
			}
			k.mem.WriteUint64Le(uint32(s[2]), k.clockNs(id))
			s[0] = errnoSuccess
		},
		"random_get": func(_ context.Context, _ api.Module, s []uint64) {
			rand.Read(k.bytes(uint32(s[0]), uint32(s[1])))
			s[0] = errnoSuccess
		},
		"fd_write": func(_ context.Context, _ api.Module, s []uint64) {
			fd, iovs, n := uint32(s[0]), uint32(s[1]), uint32(s[2])
			if fd != 1 && fd != 2 {
				s[0] = errnoBadf
				return
			}
			total := uint32(0)
			for i := range n {
				p, l := k.u32(iovs+8*i), k.u32(iovs+8*i+4)
				if l == 0 {
					continue
				}
				b := k.bytes(p, l)
				if fd == 1 {
					k.c.stdout.Write(b)
				} else {
					// What the kernel logs here is shown only if it panics: keep the end of it.
					k.stderr = append(k.stderr, b...)
					k.stderr = k.stderr[max(0, len(k.stderr)-4096):]
				}
				total += l
			}
			k.mem.WriteUint32Le(uint32(s[3]), total)
			s[0] = errnoSuccess
		},
		"fd_read": func(_ context.Context, _ api.Module, s []uint64) {
			k.flushIRQ()
			fd, iovs, n := uint32(s[0]), uint32(s[1]), uint32(s[2])
			read := func(src []byte) (total int) {
				for i := range n {
					p, l := k.u32(iovs+8*i), k.u32(iovs+8*i+4)
					c := copy(k.bytes(p, l), src[total:])
					total += c
					if c < int(l) {
						break
					}
				}
				return total
			}
			var total int
			if f := k.files[fd]; fd == 0 {
				k.inMu.Lock()
				total = read(k.input)
				k.input = k.input[total:]
				k.inMu.Unlock()
				if total == 0 && n > 0 {
					s[0] = errnoAgain
					return
				}
			} else if f != nil {
				total = read(f.data[f.pos:])
				f.pos += total
			} else {
				s[0] = errnoBadf
				return
			}
			k.mem.WriteUint32Le(uint32(s[3]), uint32(total))
			s[0] = errnoSuccess
		},
		"fd_close": func(_ context.Context, _ api.Module, s []uint64) {
			fd := uint32(s[0])
			if k.files[fd] == nil {
				s[0] = errnoBadf
				return
			}
			delete(k.files, fd)
			s[0] = errnoSuccess
		},
		"fd_filestat_get": func(_ context.Context, _ api.Module, s []uint64) {
			fd, buf := uint32(s[0]), uint32(s[1])
			f := k.files[fd]
			if fd > preopen && f == nil {
				s[0] = errnoBadf
				return
			}
			k.mem.Write(buf, make([]byte, 64))
			typ := byte(2) // character device: stdin, stdout and stderr.
			switch {
			case fd == preopen:
				typ = 3 // directory
			case f != nil:
				typ = 4 // regular file
				k.mem.WriteUint64Le(buf+32, uint64(len(f.data)))
			}
			k.mem.WriteByte(buf+16, typ)
			k.mem.WriteUint64Le(buf+24, 1)
			s[0] = errnoSuccess
		},
		"fd_prestat_get": func(_ context.Context, _ api.Module, s []uint64) {
			if uint32(s[0]) != preopen {
				s[0] = errnoBadf
				return
			}
			k.mem.WriteUint32Le(uint32(s[1]), 0)
			k.mem.WriteUint32Le(uint32(s[1])+4, 1)
			s[0] = errnoSuccess
		},
		"fd_prestat_dir_name": func(_ context.Context, _ api.Module, s []uint64) {
			if uint32(s[0]) != preopen {
				s[0] = errnoBadf
				return
			}
			k.mem.Write(uint32(s[1]), []byte("/")[:min(1, s[2])])
			s[0] = errnoSuccess
		},
		"path_open": func(_ context.Context, _ api.Module, s []uint64) {
			dirfd, path, plen, oflags, opened := uint32(s[0]), uint32(s[2]), uint32(s[3]), uint32(s[4]), uint32(s[8])
			switch {
			case dirfd != preopen:
				s[0] = errnoBadf
			case oflags&(1|8) != 0: // creat, trunc
				s[0] = errnoRofs
			case strings.TrimLeft(string(k.bytes(path, plen)), "./") != "initrd" || k.initrd == nil:
				s[0] = errnoNoent
			case oflags&2 != 0: // directory
				s[0] = errnoNotdir
			default:
				fd := uint32(preopen + 1)
				for k.files[fd] != nil {
					fd++
				}
				k.files[fd] = &file{data: k.initrd}
				k.mem.WriteUint32Le(opened, fd)
				s[0] = errnoSuccess
			}
		},
		"poll_oneoff": k.pollOneoff,
		"sched_yield": func(_ context.Context, _ api.Module, s []uint64) {
			k.flushIRQ()
			s[0] = errnoSuccess
		},
		"proc_exit": func(_ context.Context, _ api.Module, s []uint64) {
			k.exit(int(uint32(s[0])))
			panic(errExited)
		},
	}
}

type subscription struct {
	userdata uint64
	tag      byte // 0: clock, 1: fd_read, 2: fd_write
	clock    uint32
	deadline uint64
	fd       uint32
}

// pollOneoff waits until a subscription is ready or an interrupt is pending, whichever comes first.
func (k *kernel) pollOneoff(_ context.Context, _ api.Module, s []uint64) {
	in, out, nsubs, nevents := uint32(s[0]), uint32(s[1]), uint32(s[2]), uint32(s[3])
	if nsubs == 0 {
		s[0] = errnoInval
		return
	}
	subs := make([]subscription, nsubs)
	for i := range subs {
		b, sub := in+48*uint32(i), &subs[i]
		sub.userdata = k.u64(b)
		sub.tag, _ = k.mem.ReadByte(b + 8)
		if sub.tag != 0 {
			sub.fd = k.u32(b + 16)
			continue
		}
		sub.clock = k.u32(b + 16)
		sub.deadline = k.u64(b + 24)
		if flags, _ := k.mem.ReadUint16Le(b + 40); flags&1 == 0 { // relative
			sub.deadline += k.clockNs(sub.clock)
		}
	}
	for {
		k.flushIRQ()
		if n := k.writeReady(out, subs); n > 0 {
			k.mem.WriteUint32Le(nevents, n)
			s[0] = errnoSuccess
			return
		}
		if k.irq != 0 && k.u32(k.irq) != 0 {
			k.mem.WriteUint32Le(nevents, 0)
			s[0] = errnoSuccess
			return
		}
		wait := time.Duration(1<<63 - 1)
		for _, sub := range subs {
			if sub.tag == 0 {
				wait = min(wait, time.Duration(sub.deadline-min(sub.deadline, k.clockNs(sub.clock))))
			}
		}
		t := time.NewTimer(wait)
		select {
		case <-k.wake:
		case <-t.C:
		case <-k.ctx.Done():
		}
		t.Stop()
	}
}

// writeReady writes an event for each subscription that is ready, and returns how many it wrote.
func (k *kernel) writeReady(out uint32, subs []subscription) uint32 {
	n := uint32(0)
	for _, sub := range subs {
		var errno uint16
		var nbytes uint64
		switch f := k.files[sub.fd]; {
		case sub.tag == 0:
			if k.clockNs(sub.clock) < sub.deadline {
				continue
			}
		case sub.tag == 1 && sub.fd == 0:
			q := k.queued()
			if q == 0 {
				continue
			}
			nbytes = uint64(q)
		case sub.tag == 1 && f != nil:
			nbytes = uint64(len(f.data) - f.pos)
		case sub.tag == 2 && (sub.fd == 1 || sub.fd == 2):
		default:
			errno = errnoBadf
		}
		b := out + 32*n
		k.mem.Write(b, make([]byte, 32))
		k.mem.WriteUint64Le(b, sub.userdata)
		k.mem.WriteUint16Le(b+8, errno)
		k.mem.WriteByte(b+10, sub.tag)
		k.mem.WriteUint64Le(b+16, nbytes)
		n++
	}
	return n
}
