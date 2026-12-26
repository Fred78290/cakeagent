import Foundation
import NIOPosix
import System

public extension FileHandle {
	func getTermSize() -> (rows: Int32, cols: Int32) {
		var rows: UInt16 = 0
		var cols: UInt16 = 0

		if self.isTTY() {
			var size = winsize()

			if ioctl(self.fileDescriptor, TIOCGWINSZ, &size) == 0 {
				rows = size.ws_row
				cols = size.ws_col
			}
		}

		return (Int32(rows), Int32(cols))
	}

	func closeOnExec() throws {
		if fcntl(self.fileDescriptor, F_SETFD, FD_CLOEXEC) < 0 {
			throw Errno(rawValue: errno)
		}
	}

	func setNonblock() throws {
		if fcntl(self.fileDescriptor, F_SETFL, O_NONBLOCK) < 0 {
			throw Errno(rawValue: errno)
		}
	}

	func setTermSize(rows: Int32, cols: Int32) throws {
		if self.isTTY() {
			var size = winsize()

			size.ws_row = UInt16(rows)
			size.ws_col = UInt16(cols)

			if ioctl(self.fileDescriptor, TIOCSWINSZ, &size) != 0 {
				throw Errno(rawValue: errno)
			}
		}
	}

	func isTTY() -> Bool {
		return isatty(self.fileDescriptor) != 0
	}

	func getState() throws -> termios {
		var term: termios = termios()

		if self.isTTY() {
			if tcgetattr(self.fileDescriptor, &term) != 0 {
				throw Errno(rawValue: errno)
			}
		}

		return term
	}

	func makeRaw() throws -> termios {
		var term: termios = termios()

		if self.isTTY() {
			if tcgetattr(self.fileDescriptor, &term) != 0 {
				throw Errno(rawValue: errno)
			}

			var newState: termios = term

			newState.c_iflag &= UInt(IGNBRK) | ~UInt(BRKINT | INPCK | ISTRIP | IXON)
			newState.c_cflag |= UInt(CS8)
			newState.c_lflag &= ~UInt(ECHO | ICANON | IEXTEN | ISIG)
			newState.c_cc.16 = 1
			newState.c_cc.17 = 17

			try self.setAttributes(&newState)
		}

		return term
	}

	func cfmakeRaw() throws -> termios {
		var term: termios = termios()

		if self.isTTY(){
			if tcgetattr(self.fileDescriptor, &term) != 0 {
				throw Errno(rawValue: errno)
			}

			var newState: termios = term

			cfmakeraw(&newState)

			try self.setAttributes(&newState)
		}

		return term
	}

	func restoreState(_ term: UnsafePointer<termios>) throws {
		if self.isTTY() {
			try self.setAttributes(term)
		}
	}

	/// `tcsetattr` on this terminal. The App Sandbox refuses it (EPERM) on a terminal the process inherited, such as
	/// the one `caked` or `cakectl` from the App Store is started in. With `com.apple.security.device.serial` it
	/// allows it on `/dev/tty`, which is the same terminal when this one is the process's controlling terminal.
	private func setAttributes(_ term: UnsafePointer<termios>) throws {
		if tcsetattr(self.fileDescriptor, TCSANOW, term) == 0 {
			return
		}

		let error = errno

		if error == EPERM && self.isControllingTerminal() {
			let terminal = open("/dev/tty", O_RDWR | O_NOCTTY | O_CLOEXEC)

			if terminal >= 0 {
				defer { _ = Darwin.close(terminal) }

				if tcsetattr(terminal, TCSANOW, term) == 0 {
					return
				}
			}

			throw Errno(rawValue: errno)
		}

		throw Errno(rawValue: error)
	}

	/// `tcgetsid` would tell, but the sandbox refuses it too.
	private func isControllingTerminal() -> Bool {
		var process = kinfo_proc()
		var size = MemoryLayout<kinfo_proc>.size
		var name: [Int32] = [CTL_KERN, KERN_PROC, KERN_PROC_PID, getpid()]
		var s: stat = .init()

		guard sysctl(&name, u_int(name.count), &process, &size, nil, 0) == 0, Darwin.fstat(self.fileDescriptor, &s) == 0 else {
			return false
		}

		return process.kp_eproc.e_tdev == s.st_rdev
	}

	func fileDescriptorIsFile() throws -> Bool {
        var s: stat = .init()
		
		if Darwin.fstat(self.fileDescriptor, &s) != 0 {
			throw Errno(rawValue: errno)
		}

        switch s.st_mode & S_IFMT {
        case S_IFREG, S_IFDIR, S_IFLNK, S_IFBLK:
            return true
        default:
            return false
        }
	}
}
