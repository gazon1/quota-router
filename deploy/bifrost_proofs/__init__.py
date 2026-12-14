"""The shared parts of the proofs of the Bifrost gateway.

The proofs of the image, of the cancellation and of the overlay measure the
same things in the same way. What they share is kept here and stays small:
the identity of a dispatch, a bounded wait that never guesses and the
ownership of the Docker resources of a run.

The HTTP clients are HTTPX, the concurrency is AnyIO and the tests are
pytest: this package adds no framework of its own.
"""
