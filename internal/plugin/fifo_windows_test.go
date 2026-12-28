package plugin

// makeFIFO makes nothing: Windows keeps no FIFO in a folder.
func makeFIFO(string) error { return nil }
