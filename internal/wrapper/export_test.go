package wrapper

// BeforeUpdate makes fn run between building a commit and moving the ref. The
// tests are outside the package, as testkit's service imports it.
func (w *Writer) BeforeUpdate(fn func(attempt int)) { w.beforeUpdate = fn }
