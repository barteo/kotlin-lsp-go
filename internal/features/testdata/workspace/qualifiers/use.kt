package q.use

import q.events.Bus
import q.events.Bus.send
import q.events.Event
import q.events.Event.Companion.KEY
import q.events.Event.Kind
import q.events.Event.Kind.Exit
import q.events.Event.Level.*
import q.events.Event as Aliased

fun use(k: Event.Kind, l: List<Event.Kind.Go>) {
    /*|*/Event.create(Event.KEY)
    Event.last = 2
    Bus.send(Event./*|*/Kind.Exit)
    Bus.send(Event.Kind.Go("x"))
    q.events.Event.create(2)
    if (k is Event.Kind.Go || k == Event.Kind.Exit) Bus.Topic()
    val c = Event::class
    val f = Event.Kind.Go::to
    Aliased.create(3)
    Aliased.Kind.Go("y").show()
    val s = when (Event.Level.LOW) {
        Event.Level.LOW -> 1
        Event.Level.HIGH -> KEY
    }
}

fun broken() {
    missing(Event.create(1), Event.Kind.Exit)
    missing<Event>().then { Event.KEY }
    val e: Missing<Event.Kind>? = null
}
