package q.events

class /*|*/Event private constructor() {
    companion object {
        const val /*|*/KEY = 1
        var last = 0
        fun /*|*/create(n: Int): Event = Event()
    }

    sealed class /*|*/Kind {
        object Exit : Kind()
        data class Go(val to: String) : Kind()
    }

    enum class Level { LOW, HIGH }
}

object /*|*/Bus {
    val size = 1
    fun /*|*/send(k: Event.Kind) {}
    class Topic
}

fun Event.Kind.show() = 1
